package console

import "net/http"

func WebChatAssets() http.Handler {
	mux := http.NewServeMux()
	for path, asset := range map[string]string{
		"/conversation.js": "conversation.js",
		"/mcp-app.js":      "mcp-app.js",
		"/daily.js":        "daily.js",
		"/widget-host":     "widget.html",
		"/media.js":        "media.js", "/media-input.js": "media-input.js",
		"/{$}": "webchat.html", "/webchat.css": "webchat.css", "/webchat.js": "webchat.js",
		"/manrope.woff2": "manrope.woff2", "/vendor.js": "vendor.js", "/notices.txt": "notices.txt", "/theme.js": "theme.js",
	} {
		mux.HandleFunc("GET "+path, func(out http.ResponseWriter, req *http.Request) {
			http.ServeFileFS(out, req, files, "assets/"+asset)
		})
	}

	return mux
}
