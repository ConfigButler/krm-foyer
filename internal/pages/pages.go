// Package pages renders the few pages krm-foyer serves itself (docs/frontend.md):
// Go templates and a stylesheet, embedded. The pages run no script. The one script
// among the assets, foyer.js, is the helper for applications on the same origin.
package pages

import (
	"bytes"
	"embed"
	"html/template"
	"io/fs"
	"net/http"
	"strconv"
)

//go:embed templates assets
var files embed.FS

var templates = template.Must(template.ParseFS(files, "templates/*.html"))

// CSP is the policy on every page: same-origin stylesheets and images, nothing else.
// No inline script can run, and no page can be framed.
const CSP = "default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// Assets is the stylesheet, the images and the browser helper, served under /_foyer/.
func Assets() fs.FS {
	assets, err := fs.Sub(files, "assets")
	if err != nil {
		panic(err) // the embed pattern above guarantees the directory exists
	}
	return assets
}

// Render answers with the named page and status. Pages are never cached: they can
// show who is signed in.
func Render(w http.ResponseWriter, status int, name string, data any) {
	render(w, status, name, data, "no-referrer")
}

// RenderForm is Render for a page with forms that post. A browser that may give no referrer
// posts them with "Origin: null", which every check of the origin refuses. This tells it to
// name the page, and only to this origin.
func RenderForm(w http.ResponseWriter, status int, name string, data any) {
	render(w, status, name, data, "same-origin")
}

func render(w http.ResponseWriter, status int, name string, data any, referrer string) {
	var body bytes.Buffer
	if err := templates.ExecuteTemplate(&body, name, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(body.Len()))
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", CSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", referrer)
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}
