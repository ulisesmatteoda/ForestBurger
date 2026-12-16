package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"forestburger/auth"
	sqlc "forestburger/db/sqlc"
	handlers "forestburger/handlers"
	"forestburger/seed"
	"forestburger/views"

	_ "github.com/lib/pq"
)

// schema es db/schema.sql, metido en el binario: se corre en cada arranque (es idempotente), así
// una base nueva (la de Railway) queda lista sin herramientas de migración.
//
//go:embed db/schema.sql
var schema string

func main() {
	// En producción no puede haber nada de desarrollo (admin con contraseña del .env, datos de
	// prueba): si quedó alguna variable, no arranca.
	if err := revisarProduccion(); err != nil {
		log.Fatal(err)
	}
	// Sin SESSION_SECRET no se pueden firmar las sesiones: mejor no arrancar que arrancar inseguro.
	if err := auth.CargarConfig(); err != nil {
		log.Fatal(err)
	}

	// Cadena de conexión: se toma de DATABASE_URL o se usa la misma que el Makefile y los tests.
	connStr := os.Getenv("DATABASE_URL")
	if connStr == "" {
		connStr = "postgres://usuario:password@localhost:5432/forestburger?sslmode=disable"
	}

	// sql.Open no conecta realmente, por eso se verifica con Ping.
	conn, err := sql.Open("postgres", connStr)
	if err != nil {
		log.Fatalf("Error abriendo conexión: %v", err)
	}
	defer conn.Close()

	if err := conn.Ping(); err != nil {
		log.Fatalf("No se pudo conectar a la base de datos: %v", err)
	}
	log.Println("Conectado a la base de datos")

	// El pool: que las conexiones queden abiertas y se reusen. Con los valores por defecto (2
	// ociosas) cada pico de pedidos abría conexiones nuevas, y cada una cuesta TCP + login.
	conn.SetMaxOpenConns(20)
	conn.SetMaxIdleConns(10)
	conn.SetConnMaxIdleTime(5 * time.Minute)
	log.Printf("Latencia a la base: %s (promedio de 5)", latenciaBase(conn))

	// El schema va antes que todo lo que usa las tablas (el admin de desarrollo, el seed).
	if _, err := conn.Exec(schema); err != nil {
		log.Fatalf("No se pudo aplicar db/schema.sql: %v", err)
	}
	log.Println("Schema al día")

	// Instancia del repositorio generado por sqlc.
	queries := sqlc.New(conn)
	// Instancio api para llamar los metodos de endpoints
	api := handlers.NewAPI(conn)
	// Las fotos: al disco (uploads/) o a R2 si están sus variables. A medias, no arranca.
	if err := api.ConfigurarFotos(); err != nil {
		log.Fatal(err)
	}
	// Las notificaciones push: con las claves VAPID, prendidas; sin ninguna, apagadas.
	if err := api.ConfigurarPush(); err != nil {
		log.Fatal(err)
	}
	// AMBIENTE=staging: franja "ambiente de prueba" y que los buscadores no lo indexen.
	staging := os.Getenv("AMBIENTE") == "staging"
	if os.Getenv("AMBIENTE") == "produccion" {
		log.Println("Ambiente de producción (AMBIENTE=produccion): cookie Secure y sin variables DEV_*")
	}
	views.Staging = staging
	if staging {
		log.Println("Ambiente de prueba (AMBIENTE=staging)")
	}

	// Solo en desarrollo (DEV_ADMIN_EMAIL y DEV_ADMIN_PASSWORD en el .env): deja un admin listo para
	// entrar (make run-app arranca con la base vacía). Si falla, se avisa pero la app arranca igual.
	if email, err := auth.AdminDesarrollo(context.Background(), queries); err != nil {
		log.Printf("Admin de desarrollo: %v", err)
	} else if email != "" {
		log.Printf("Admin de desarrollo listo: %s", email)
	}

	// Solo en desarrollo (DEV_DATOS_PRUEBA=1) y con la base sin productos: carga productos, extras,
	// ajustes y pedidos de los últimos días para poder ver el panel. Una sola vez.
	if res, err := seed.DatosPrueba(context.Background(), conn); err != nil {
		log.Printf("Datos de prueba: %v", err)
	} else if res.Productos > 0 {
		log.Printf("Datos de prueba cargados: %d productos, %d extras, %d pedidos", res.Productos, res.Extras, res.Pedidos)
	}

	views.VersionEstilos = versionDe("static/styles.css")
	views.VersionPanelJS = versionDe("static/panel.js")
	views.VersionHtmx = versionDe("static/htmx.min.js")
	views.VersionCliente = versionDe("static/cliente.css")

	// Router: acá se registran los handlers de la API, que reciben queries.
	mux := http.NewServeMux()
	mux.Handle("GET /static/", cacheEstaticos(http.StripPrefix("/static/", http.FileServer(http.Dir("static")))))

	// /login y /logout son públicos; todo /admin pasa por el middleware de sesión.
	api.Rutas(mux)

	handler := armarHandler(mux, staging, api.URLFotos())

	// Railway (y otros) dicen en qué puerto escuchar con PORT; en local, 8080 como siempre.
	puerto := os.Getenv("PORT")
	if puerto == "" {
		puerto = "8080"
	}
	log.Printf("Servidor escuchando en %s", urlPublica(puerto))
	log.Fatal(nuevoServidor(":"+puerto, handler).ListenAndServe())
}

// nuevoServidor arma el servidor con tiempos máximos: http.ListenAndServe no tiene ninguno, y un
// cliente que abre conexiones y manda los headers de a un byte las deja ocupadas para siempre.
func nuevoServidor(direccion string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:    direccion,
		Handler: handler,
		// Para mandar los headers del pedido: un navegador tarda milisegundos.
		ReadHeaderTimeout: 5 * time.Second,
		// Para el pedido entero: alcanza para subir una foto de 5 MB con una conexión lenta.
		ReadTimeout: 30 * time.Second,
		// Para responder: lo más lento es "Probar" de las notificaciones, que espera hasta 15 s.
		WriteTimeout: 30 * time.Second,
		// Una conexión que quedó abierta sin pedidos (keep-alive) se cierra a los 2 minutos.
		IdleTimeout: 120 * time.Second,
	}
}

// variablesDesarrollo son las que solo tienen sentido en la compu: en producción no pueden estar.
var variablesDesarrollo = []string{"DEV_ADMIN_EMAIL", "DEV_ADMIN_PASSWORD", "DEV_DATOS_PRUEBA"}

// revisarProduccion: con AMBIENTE=produccion, da error si quedó alguna variable de desarrollo (un
// admin con la contraseña del .env, o datos de prueba mezclados con los pedidos de verdad).
func revisarProduccion() error {
	if os.Getenv("AMBIENTE") != "produccion" {
		return nil
	}
	var hay []string
	for _, v := range variablesDesarrollo {
		if os.Getenv(v) != "" {
			hay = append(hay, v)
		}
	}
	if len(hay) > 0 {
		return errors.New("AMBIENTE=produccion pero están " + strings.Join(hay, ", ") + ": son solo para desarrollo, sacalas de las variables del servicio")
	}
	return nil
}

// armarHandler pone los middlewares que van en todas las respuestas: las cabeceras de seguridad,
// la medición (Server-Timing y el log de los lentos) y, en staging, el noindex. urlFotos es la de
// R2 ("" si las fotos van al disco), para la Content-Security-Policy.
func armarHandler(mux http.Handler, staging bool, urlFotos string) http.Handler {
	h := cabecerasSeguridad(medirPedidos(mux), urlFotos)
	if staging {
		h = noIndexar(h)
	}
	return h
}

// politicaContenido arma la Content-Security-Policy: le dice al navegador de dónde puede cargar
// cada cosa, así un script inyectado (si alguna vez se escapara algo mal) no corre ni manda datos
// afuera. Lo que usa la app:
//   - scripts: solo los propios (htmx.min.js y panel.js, servidos por la app). Nada inline y sin
//     eval (htmx va con allowEval en false);
//   - estilos: los propios y la hoja de Google Fonts. 'unsafe-inline' porque las vistas usan
//     atributos style (--alto, --columnas, --avance) y htmx agrega un <style> para sus indicadores;
//   - imágenes: las propias, data: (la vista previa de la foto antes de subirla) y las de R2;
//   - connect: htmx y los fetch del push van a la propia app;
//   - frame-ancestors 'none': nadie puede meter la app en un iframe (clickjacking).
func politicaContenido(urlFotos string) string {
	img := "'self' data:"
	if u, err := url.Parse(urlFotos); urlFotos != "" && err == nil && u.Host != "" {
		img += " " + u.Scheme + "://" + u.Host // solo el origen: con el camino, CSP pide que coincida exacto
	}
	return strings.Join([]string{
		"default-src 'self'",
		"script-src 'self'",
		"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com",
		"font-src https://fonts.gstatic.com",
		"img-src " + img,
		"connect-src 'self'",
		"media-src 'self'",
		"worker-src 'self'",
		"manifest-src 'self'",
		"base-uri 'self'",
		"form-action 'self'",
		"frame-ancestors 'none'",
	}, "; ")
}

// cabecerasSeguridad pone en todas las respuestas las cabeceras que le piden al navegador que sea
// más estricto: que no adivine el tipo de un archivo (nosniff), que no mande la URL a otros sitios
// (Referrer-Policy), que no deje meter la página en un iframe (X-Frame-Options, para navegadores
// viejos; los nuevos usan frame-ancestors) y la CSP.
func cabecerasSeguridad(next http.Handler, urlFotos string) http.Handler {
	csp := politicaContenido(urlFotos)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", csp)
		next.ServeHTTP(w, r)
	})
}

// urlPublica es la dirección por la que se entra: la que da Railway si está, o localhost.
func urlPublica(puerto string) string {
	if dominio := os.Getenv("RAILWAY_PUBLIC_DOMAIN"); dominio != "" {
		return "https://" + dominio
	}
	return "http://localhost:" + puerto
}

// noIndexar le dice a los buscadores que no indexen nada (el ambiente de prueba): también las
// fotos y los archivos de static/, que no llevan el <meta>.
func noIndexar(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", "noindex")
		next.ServeHTTP(w, r)
	})
}

// cacheEstaticos: lo que se pide con ?v=<hash> (styles.css, cliente.css, panel.js) se guarda en
// el navegador para siempre, porque si el archivo cambia, cambia el hash y la URL. Lo demás (logo,
// íconos) se revalida cada vez (no-cache: si no cambió, un 304 sin descargarlo), así un cambio se
// ve enseguida.
func cacheEstaticos(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

// umbralLento: los pedidos que tardan más que esto en la app se anotan en el log.
const umbralLento = 200 * time.Millisecond

// medirPedidos anota cuánto tarda la app en cada pedido: en el header Server-Timing (se ve en el
// navegador, DevTools → Red → Timing) y en el log si pasa de umbralLento. Sirve para separar lo que
// tarda el código de lo que tarda la red (el "Total Duration" de Railway incluye su proxy).
func medirPedidos(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := &respuestaMedida{ResponseWriter: w, inicio: time.Now(), status: http.StatusOK}
		next.ServeHTTP(m, r)
		if d := time.Since(m.inicio); d > umbralLento {
			log.Printf("Lento: %s %s → %d en %s", r.Method, r.URL.Path, m.status, d.Round(time.Millisecond))
		}
	})
}

// respuestaMedida pone Server-Timing justo antes de mandar los headers (después ya no se puede):
// es lo que tardó el handler hasta empezar a responder.
type respuestaMedida struct {
	http.ResponseWriter
	inicio   time.Time
	status   int
	escribio bool
}

func (m *respuestaMedida) WriteHeader(status int) {
	if !m.escribio {
		m.escribio, m.status = true, status
		ms := float64(time.Since(m.inicio).Microseconds()) / 1000
		m.Header().Set("Server-Timing", fmt.Sprintf("app;dur=%.1f", ms))
	}
	m.ResponseWriter.WriteHeader(status)
}

func (m *respuestaMedida) Write(b []byte) (int, error) {
	if !m.escribio {
		m.WriteHeader(http.StatusOK)
	}
	return m.ResponseWriter.Write(b)
}

// latenciaBase mide cuánto tarda un viaje a la base (el promedio de 5 pings). En la misma región
// tiene que ser de pocos milisegundos; mucho más es un problema de red, no de código.
func latenciaBase(conn *sql.DB) time.Duration {
	var total time.Duration
	for range 5 {
		inicio := time.Now()
		if err := conn.Ping(); err != nil {
			return 0
		}
		total += time.Since(inicio)
	}
	return (total / 5).Round(10 * time.Microsecond)
}

// versionDe devuelve un pedazo del hash del archivo: cambia solo cuando cambia su contenido. Si no
// lo puede leer devuelve "", y la página funciona igual (sin versión en la URL).
func versionDe(ruta string) string {
	contenido, err := os.ReadFile(ruta)
	if err != nil {
		return ""
	}
	suma := sha256.Sum256(contenido)
	return hex.EncodeToString(suma[:])[:10]
}
