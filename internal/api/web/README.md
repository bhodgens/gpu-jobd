# web UI static assets

Embedded by internal/api/web.go via `//go:embed all:web`. The real SPA
files (index.html, app.js, style.css) are owned by lane W2 and live
beside this README; this placeholder only exists so the embed
directive compiles while W2 is in flight.
