package console

import (
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"strings"
)

func NewDoctor(host string, actions http.Handler) (http.Handler, string) {
	key := rand.Text()
	console := &Console{host: host, digest: sha256.Sum256([]byte(key)), doctor: actions}
	return console, "http://" + host + "/#" + key
}

func (console *Console) serveDoctor(out http.ResponseWriter, req *http.Request) {
	switch req.Method + " " + req.URL.Path {
	case "GET /":
		http.ServeFileFS(out, req, files, "assets/doctor.html")

	case "GET /doctor.js", "GET /doctor.css", "GET /webchat.css", "GET /conversation.js",
		"GET /theme.js", "GET /vendor.js", "GET /notices.txt", "GET /manrope.woff2":
		http.ServeFileFS(out, req, files, "assets"+req.URL.Path)

	case "POST /api/doctor", "POST /api/doctor/webchat":
		key, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !ok || !console.authorized(key) {
			http.Error(out, "Open the full private doctor link from the terminal.", http.StatusUnauthorized)
			return
		}

		console.doctor.ServeHTTP(out, req)

	default:
		http.NotFound(out, req)
	}
}
