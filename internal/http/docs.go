package http

import (
	"embed"
	"net/http"
)

//go:embed docs/index.html docs/openapi.yaml
var documentation embed.FS

type chiRouter interface {
	Get(pattern string, handler http.HandlerFunc)
}

func registerDocsRoutes(router chiRouter) {
	router.Get("/docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		page, err := documentation.ReadFile("docs/index.html")
		if err != nil {
			http.Error(w, "Documentation unavailable", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(page)
	})

	router.Get("/docs/openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		spec, err := documentation.ReadFile("docs/openapi.yaml")
		if err != nil {
			http.Error(w, "OpenAPI specification unavailable", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(spec)
	})
}
