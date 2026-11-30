package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNoIndexar(t *testing.T) {
	h := noIndexar(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/styles.css", nil))
	if rec.Header().Get("X-Robots-Tag") != "noindex" {
		t.Error("en staging toda respuesta lleva X-Robots-Tag: noindex")
	}
}

func TestURLPublica(t *testing.T) {
	t.Setenv("RAILWAY_PUBLIC_DOMAIN", "")
	if got := urlPublica("8091"); got != "http://localhost:8091" {
		t.Errorf("en local: %q", got)
	}
	t.Setenv("RAILWAY_PUBLIC_DOMAIN", "forestburger-staging.up.railway.app")
	if got := urlPublica("8080"); got != "https://forestburger-staging.up.railway.app" {
		t.Errorf("en Railway: %q", got)
	}
}

// El schema embebido es el de db/schema.sql.
func TestSchemaEmbebido(t *testing.T) {
	if len(schema) < 100 {
		t.Error("db/schema.sql no quedó dentro del binario")
	}
}

func TestMedirPedidos_ServerTiming(t *testing.T) {
	h := medirPedidos(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/pedidos/aviso", nil))
	if rec.Code != http.StatusNoContent || !strings.HasPrefix(rec.Header().Get("Server-Timing"), "app;dur=") {
		t.Errorf("status %d, Server-Timing %q", rec.Code, rec.Header().Get("Server-Timing"))
	}
	// También cuando el handler escribe sin WriteHeader.
	h = medirPedidos(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hola")) }))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Header().Get("Server-Timing") == "" || rec.Body.String() != "hola" {
		t.Error("Server-Timing tendría que ir también sin WriteHeader explícito")
	}
}

func TestCacheEstaticos(t *testing.T) {
	h := cacheEstaticos(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for ruta, quiero := range map[string]string{
		"/static/styles.css?v=abc123":  "public, max-age=31536000, immutable",
		"/static/img/pinos.svg":        "no-cache",
		"/static/manifest.json?otro=1": "no-cache",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ruta, nil))
		if got := rec.Header().Get("Cache-Control"); got != quiero {
			t.Errorf("%s: Cache-Control %q, quiero %q", ruta, got, quiero)
		}
	}
}

// En staging van los dos: la medición y el noindex (uno no puede pisar al otro).
func TestArmarHandler(t *testing.T) {
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, staging := range []bool{true, false} {
		rec := httptest.NewRecorder()
		armarHandler(mux, staging, "").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/pedidos/aviso", nil))
		if rec.Header().Get("Server-Timing") == "" {
			t.Errorf("staging=%v: falta Server-Timing", staging)
		}
		if (rec.Header().Get("X-Robots-Tag") == "noindex") != staging {
			t.Errorf("staging=%v: X-Robots-Tag = %q", staging, rec.Header().Get("X-Robots-Tag"))
		}
	}
}

func TestCabecerasSeguridad(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hola")) })
	for _, urlFotos := range []string{"", "https://pub-x.r2.dev/fotos"} {
		rec := httptest.NewRecorder()
		armarHandler(mux, false, urlFotos).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/styles.css", nil))
		h := rec.Header()
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "same-origin" || h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("faltan cabeceras: %v", h)
		}
		csp := h.Get("Content-Security-Policy")
		for _, esperado := range []string{"frame-ancestors 'none'", "script-src 'self' https://unpkg.com;", "default-src 'self'"} {
			if !strings.Contains(csp, esperado) {
				t.Errorf("la CSP no tiene %q: %s", esperado, csp)
			}
		}
		if strings.Contains(csp, "unsafe-eval") {
			t.Error("la CSP no tiene que permitir eval")
		}
		conR2 := strings.Contains(csp, "img-src 'self' data: https://pub-x.r2.dev;")
		if conR2 != (urlFotos != "") {
			t.Errorf("urlFotos=%q: img-src mal: %s", urlFotos, csp)
		}
	}
}

func TestRevisarProduccion(t *testing.T) {
	for _, v := range variablesDesarrollo {
		t.Setenv(v, "")
	}
	t.Setenv("AMBIENTE", "")
	t.Setenv("DEV_DATOS_PRUEBA", "1")
	if err := revisarProduccion(); err != nil {
		t.Errorf("fuera de producción no se revisa: %v", err)
	}
	t.Setenv("AMBIENTE", "produccion")
	t.Setenv("DEV_DATOS_PRUEBA", "")
	if err := revisarProduccion(); err != nil {
		t.Errorf("producción limpia: %v", err)
	}
	for _, v := range variablesDesarrollo {
		t.Run(v, func(t *testing.T) {
			t.Setenv(v, "algo")
			if err := revisarProduccion(); err == nil || !strings.Contains(err.Error(), v) {
				t.Errorf("con %s tendría que no arrancar y decirlo: %v", v, err)
			}
		})
	}
}

func TestNuevoServidor_Timeouts(t *testing.T) {
	s := nuevoServidor(":0", http.NewServeMux())
	if s.ReadHeaderTimeout == 0 || s.ReadTimeout == 0 || s.WriteTimeout == 0 || s.IdleTimeout == 0 {
		t.Errorf("todos los tiempos tienen que estar: %+v", s)
	}
	if s.ReadTimeout < 30*time.Second || s.WriteTimeout < 20*time.Second {
		t.Error("tienen que alcanzar para subir una foto y para el Probar del push")
	}
}
