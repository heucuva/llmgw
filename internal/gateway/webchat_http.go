package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/heucuva/llmgw/internal/apikey"
)

type webChatKey struct{}
type doctorWebChatKey struct{}

func (handler *Handler) issueWebChatCode(out http.ResponseWriter, req *http.Request) {
	if !handler.beginRequest(out, req) {
		return
	}

	defer handler.finishRequest()
	handler.mu.Lock()
	listen := handler.config.Listen
	handler.mu.Unlock()
	if !directControlRequest(req, listen) {
		writeError(out, http.StatusForbidden, "direct local sign-in required")
		return
	}

	entry, _ := req.Context().Value(identityKey{}).(apikey.Entry)
	var code string
	var expires time.Time
	err := handler.router.options.Keys.WithOwner(entry, func(owner string) error {
		handler.mu.Lock()
		defer handler.mu.Unlock()
		if handler.closing || handler.drained != nil {
			return errWebChatDenied
		}

		var err error
		code, expires, err = handler.webchat.issue(entry, owner, time.Now().UTC())
		return err
	})
	if err != nil {
		webChatError(out, err)
		return
	}

	out.Header().Set("Content-Type", "application/json")
	json.NewEncoder(out).Encode(map[string]any{"code": code, "expires_at": expires, "url": "http://" + handler.webchat.policy.Listen + "/"})
}

func webChatError(out http.ResponseWriter, err error) {
	if errors.Is(err, errWebChatFull) {
		writeError(out, http.StatusTooManyRequests, errWebChatFull.Error())
		return
	}

	writeError(out, http.StatusUnauthorized, errWebChatDenied.Error())
}

func (handler *Handler) WebChat(assets http.Handler) http.Handler {
	if handler.webchat == nil {
		return http.NotFoundHandler()
	}

	return handler.webChatAt(assets, handler.webchat.policy.Listen)
}

// DoctorWebChat shares the temporary gateway's WebChat identity checks on
// the private doctor listener without opening a second network listener.
func (handler *Handler) DoctorWebChat(listen string) http.Handler {
	if handler.router.doctor == nil {
		return http.NotFoundHandler()
	}

	local := handler.webChatAt(http.NotFoundHandler(), listen)
	return http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		ctx := context.WithValue(req.Context(), doctorWebChatKey{}, true)
		local.ServeHTTP(out, req.WithContext(ctx))
	})
}

func (handler *Handler) webChatAt(assets http.Handler, listen string) http.Handler {
	access := handler.webchat
	if access == nil {
		return http.NotFoundHandler()
	}

	permissions := handler.router.permissions
	api := http.NewServeMux()
	apps := handler.config.MCP != nil
	daily := handler.config.Sessions.Daily != nil
	if daily {
		api.HandleFunc("POST /v1/daily/{action}", permissions.require(scopeDaily, handler.dailyRequest))
	}
	media := handler.config.Sessions.Media != nil
	if media {
		api.HandleFunc("POST /v1/media/{action}", permissions.require(scopeMediaRead, handler.serveMedia))
	}
	if apps {
		api.HandleFunc("POST /v1/mcp/{action}", permissions.require(scopeMCPRead, permissions.require(scopeMCPApp, handler.mcpRequest)))
	}
	api.HandleFunc("GET /v1/sessions", handler.serveSession)
	api.HandleFunc("GET /v1/sessions/{id}", handler.serveSession)
	api.HandleFunc("POST /v1/sessions/search", handler.serveSession)
	api.HandleFunc("POST /v1/sessions", permissions.require(scopeSessionWrite, handler.serveSession))
	api.HandleFunc("POST /v1/sessions/{id}/turns", permissions.require(scopeSessionWrite, permissions.require(scopeChat, handler.serveSessionTurn)))
	api.HandleFunc("GET /v1/sessions/{id}/draft", handler.sessionDraft)
	api.HandleFunc("PUT /v1/sessions/{id}/draft", permissions.require(scopeSessionWrite, handler.sessionDraft))
	api.HandleFunc("DELETE /v1/sessions/{id}/draft", permissions.require(scopeSessionWrite, handler.sessionDraft))
	limited := permissions.limitPrincipals(api)
	return http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		out.Header().Set("Cache-Control", "no-store")
		out.Header().Set("X-Content-Type-Options", "nosniff")
		out.Header().Set("Referrer-Policy", "no-referrer")
		out.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		out.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		out.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if media {
			out.Header().Set("Content-Security-Policy", strings.Replace(out.Header().Get("Content-Security-Policy"), "img-src 'self'", "img-src 'self' blob:; media-src blob:", 1))
			out.Header().Set("Permissions-Policy", "camera=(), microphone=(self)")
		}
		origin := req.Header.Values("Origin")
		read := req.Method == http.MethodGet || req.Method == http.MethodHead
		site := req.Header.Get("Sec-Fetch-Site")
		if !directLoopbackRequest(req, listen) || site != "" && site != "same-origin" && site != "none" ||
			(!read || len(origin) != 0) && (len(origin) != 1 || origin[0] != "http://"+listen) {
			writeError(out, http.StatusForbidden, "local webchat origin required")
			return
		}

		widgets := daily && handler.config.Sessions.Daily.Widgets
		if (apps || widgets) && read && req.URL.Path == "/" {
			out.Header().Set("Content-Security-Policy", out.Header().Get("Content-Security-Policy")+"; frame-src 'self'")
		}
		if read && req.URL.Path == "/widget-host" {
			if !widgets {
				http.NotFound(out, req)
				return
			}
			out.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; worker-src blob:; connect-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'; sandbox allow-scripts")
			out.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), clipboard-read=(), clipboard-write=(), display-capture=()")
		}
		if apps && read && req.URL.Path == "/app-host" {
			out.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; frame-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'; sandbox allow-scripts")
			out.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), clipboard-read=(), clipboard-write=(), display-capture=()")
			out.Header().Set("Content-Type", "text/html; charset=utf-8")
			out.Write([]byte(`<!doctype html><meta charset=utf-8><script>
addEventListener("message", function start(e) {
  if(e.source !== parent || !e.data || typeof e.data.html !== "string") return;
  removeEventListener("message",start);
  const frame=document.createElement("iframe");
  frame.sandbox="allow-scripts"; frame.style="border:0;width:100%;height:94vh";
  frame.srcdoc='<meta http-equiv="Content-Security-Policy" content="frame-src &apos;none&apos;">'+e.data.html;
  frame.onload=()=>{frame.onload=()=>frame.remove()};
  document.body.append(frame);
  addEventListener("message", ev=>{
    if(ev.source===frame.contentWindow && ev.origin==="null"){
      try {
        const json=JSON.stringify(ev.data);
        if(json && json.length<=4096) parent.postMessage(JSON.parse(json),"*");
      } catch { /* Non-JSON messages are not part of the bridge. */ }
    }
    if(ev.source===parent) frame.contentWindow.postMessage(ev.data,"*");
  });
});
</script><body>`))
			return
		}

		if read && !strings.HasPrefix(req.URL.Path, "/v1/") {
			assets.ServeHTTP(out, req)
			return
		}

		if !handler.beginRequest(out, req) {
			return
		}

		defer handler.finishRequest()
		headers := req.Header.Values("Authorization")
		req.Header.Del("Authorization")
		if len(headers) != 1 {
			webChatError(out, errWebChatDenied)
			return
		}

		scheme, token, _ := strings.Cut(headers[0], " ")
		var grant webChatGrant
		login := req.Method == http.MethodPost && req.URL.Path == "/v1/login"
		if login && scheme == "Code" {
			var err error
			token, grant, err = access.redeem(token, time.Now().UTC())
			if err != nil {
				webChatError(out, err)
				return
			}
		} else if !login && scheme == "Bearer" {
			var ok bool
			grant, ok = access.lookup(token)
			if !ok {
				webChatError(out, errWebChatDenied)
				return
			}
		} else {
			webChatError(out, errWebChatDenied)
			return
		}

		if req.Method == http.MethodPost && req.URL.Path == "/v1/logout" {
			access.revoke(token)
			out.WriteHeader(http.StatusNoContent)
			return
		}

		err := handler.router.options.Keys.WithOwner(grant.entry, func(owner string) error {
			if !grant.valid(owner, time.Now()) {
				return errWebChatDenied
			}

			return nil
		})
		if err != nil {
			access.revoke(token)
			webChatError(out, err)
			return
		}

		if login {
			out.Header().Set("Content-Type", "application/json")
			json.NewEncoder(out).Encode(map[string]any{"grant": token, "expires_at": grant.expires,
				"daily": daily && permissions.allows(grant.entry.Username, scopeDaily),
				"media": media && permissions.allows(grant.entry.Username, scopeMediaRead),
				"apps":  apps && permissions.allows(grant.entry.Username, scopeMCPApp) && permissions.allows(grant.entry.Username, scopeMCPConnect) && permissions.allows(grant.entry.Username, scopeMCPRead)})
			return
		}

		ctx, cancel := context.WithCancel(req.Context())
		defer cancel()
		stop := context.AfterFunc(grant.ctx, cancel)
		defer stop()
		ctx = context.WithValue(ctx, identityKey{}, grant.entry)
		ctx = context.WithValue(ctx, webChatKey{}, grant)
		clean := req.WithContext(ctx)
		clean.Header = make(http.Header)
		for _, name := range []string{"Content-Type", "If-Match", "If-None-Match"} {
			if values := req.Header.Values(name); len(values) > 0 {
				clean.Header[name] = values
			}
		}

		limited.ServeHTTP(out, clean)
	})
}
