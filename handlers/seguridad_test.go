package handlers

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// ---------- el limitador ----------

func TestLimitador_BloqueaYSeVence(t *testing.T) {
	l := nuevoLimitador(5, 15*time.Minute)
	ahora := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)
	l.ahora = func() time.Time { return ahora }
	for i := 0; i < 4; i++ {
		l.registrar("ip:1.1.1.1")
	}
	if l.bloqueado("ip:1.1.1.1") {
		t.Fatal("con 4 todavía no")
	}
	l.registrar("ip:1.1.1.1")
	if !l.bloqueado("ip:1.1.1.1") || l.bloqueado("ip:2.2.2.2") {
		t.Fatal("con 5 se bloquea esa clave y ninguna otra")
	}
	ahora = ahora.Add(15*time.Minute + time.Second)
	if l.bloqueado("ip:1.1.1.1") {
		t.Error("pasada la ventana se desbloquea")
	}
	for i := 0; i < 5; i++ {
		l.registrar("email:ana@x.com")
	}
	l.limpiar("email:ana@x.com")
	if l.bloqueado("email:ana@x.com") {
		t.Error("limpiar resetea el contador")
	}
}

// Las claves que no se usan más se borran solas: el map no crece para siempre.
func TestLimitador_LimpiaLasClavesViejas(t *testing.T) {
	l := nuevoLimitador(5, 15*time.Minute)
	ahora := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)
	l.ahora = func() time.Time { return ahora }
	for i := 0; i < 100; i++ {
		l.registrar("ip:10.0.0." + idTexto(int32(i)))
	}
	if l.claves() != 100 {
		t.Fatalf("claves = %d", l.claves())
	}
	ahora = ahora.Add(time.Hour)
	l.registrar("ip:nueva")
	if l.claves() != 1 {
		t.Errorf("después de la ventana tendría que quedar solo la nueva: %d", l.claves())
	}
}

func TestIPCliente(t *testing.T) {
	casos := []struct {
		nombre, remoto string
		xff            []string
		quiero         string
	}{
		{"el cliente inventa el primero: se toma el que agregó el proxy", "10.0.0.1:5000", []string{"6.6.6.6, 200.1.1.1"}, "200.1.1.1"},
		{"solo el del proxy", "10.0.0.1:5000", []string{"200.1.1.1"}, "200.1.1.1"},
		{"en dos headers: el último", "10.0.0.1:5000", []string{"6.6.6.6", "200.1.1.1"}, "200.1.1.1"},
		{"sin header: la conexión", "192.168.1.5:5000", nil, "192.168.1.5"},
		{"IPv6 sin header", "[::1]:5000", nil, "::1"},
	}
	for _, c := range casos {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remoto
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := ipCliente(r); got != c.quiero {
			t.Errorf("%s: %q, quiero %q", c.nombre, got, c.quiero)
		}
	}
}

// ---------- 1. límite de intentos de login ----------

func loginDesde(mux http.Handler, ip, email, password string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{"email": {email}, "password": {password}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", ip)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// Después de 5 fallos, ni la contraseña correcta entra: no se la mira. Y el mail queda bloqueado
// también desde otra IP.
func TestLogin_DemasiadosIntentos(t *testing.T) {
	mux := conAdminGuardado(t)
	for i := 0; i < 5; i++ {
		if rec := loginDesde(mux, "200.1.1.1", adminTest, "mala"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("intento %d: %d", i+1, rec.Code)
		}
	}
	rec := loginDesde(mux, "200.1.1.1", adminTest, claveTest)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "Demasiados intentos, probá en unos minutos.") || cookieSesion(rec) != nil {
		t.Fatalf("el 6.º, aun con la contraseña bien: %d, cookie %v", rec.Code, cookieSesion(rec))
	}
	if rec := loginDesde(mux, "99.9.9.9", adminTest, claveTest); rec.Code != http.StatusTooManyRequests {
		t.Errorf("el mismo mail desde otra IP también queda bloqueado: %d", rec.Code)
	}
}

// Por IP: el que prueba muchos mails distintos desde la misma conexión también se frena.
func TestLogin_DemasiadosIntentosPorIP(t *testing.T) {
	mux := conAdminGuardado(t)
	for i := 0; i < 5; i++ {
		loginDesde(mux, "200.1.1.1", "otro"+idTexto(int32(i))+"@gmail.com", "x")
	}
	if rec := loginDesde(mux, "200.1.1.1", adminTest, claveTest); rec.Code != http.StatusTooManyRequests {
		t.Errorf("desde esa IP queda bloqueado: %d", rec.Code)
	}
	if rec := loginDesde(mux, "99.9.9.9", adminTest, claveTest); rec.Code != http.StatusSeeOther {
		t.Errorf("desde otra IP, con el mail sin fallos, entra: %d", rec.Code)
	}
}

// Un login bien resetea: 4 malas, una buena, 4 malas más y todavía puede entrar.
func TestLogin_EntrarReseteaLosFallos(t *testing.T) {
	mux := conAdminGuardado(t)
	for vuelta := 0; vuelta < 2; vuelta++ {
		for i := 0; i < 4; i++ {
			loginDesde(mux, "200.1.1.1", adminTest, "mala")
		}
		if rec := loginDesde(mux, "200.1.1.1", adminTest, claveTest); rec.Code != http.StatusSeeOther {
			t.Fatalf("vuelta %d: tendría que entrar, vino %d", vuelta+1, rec.Code)
		}
	}
}

// ---------- 2. freno a pedidos falsos ----------

// pedirYConfirmar arma un pedido (una gaseosa, retiro) y lo confirma.
func pedirYConfirmar(tt tiendaTest) *httptest.ResponseRecorder {
	n := tt.nav
	n.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(tt.gaseosa.ID)}, "paso": {"1"}}, true)
	n.pedir(http.MethodPost, "/carrito/revisar", url.Values{"nombre": {"Ulises"}, "telefono": {"223 555 1234"}, "entrega": {"retiro"}, "pago": {"efectivo"}}, false)
	return n.confirmar()
}

func contarPedidos(t *testing.T, tt tiendaTest) int {
	t.Helper()
	var n int
	if err := tt.db.QueryRow(`SELECT count(*) FROM pedido`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPedido_MaximoPorHoraPorIP(t *testing.T) {
	tt := setupCliente(t)
	tt.nav.ip = "200.1.1.1"
	for i := 0; i < maxPedidosPorHora; i++ {
		if rec := pedirYConfirmar(tt); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/pedido/") {
			t.Fatalf("pedido %d: %d %s", i+1, rec.Code, rec.Header().Get("Location"))
		}
	}
	rec := pedirYConfirmar(tt)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("el pedido de más: %d", rec.Code)
	}
	debeContener(t, "pedido de más", rec.Body.String(), "Recibimos varios pedidos desde tu conexión", "WhatsApp", "CONFIRMAR PEDIDO")
	if n := contarPedidos(t, tt); n != maxPedidosPorHora {
		t.Errorf("pedidos guardados = %d, quiero %d", n, maxPedidosPorHora)
	}
	if _, hay := tt.nav.cookies[cookieCarrito]; !hay {
		t.Error("el carrito no se pierde: puede escribir por WhatsApp con el pedido a la vista")
	}
	// Desde otra conexión sí.
	tt.nav.ip = "99.9.9.9"
	if rec := tt.nav.confirmar(); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/pedido/") {
		t.Errorf("otra IP: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

// Con el honeypot lleno: se descarta en silencio (va al inicio como si nada) y no se crea nada.
func TestPedido_HoneypotSeDescarta(t *testing.T) {
	tt := setupCliente(t)
	n := tt.nav
	n.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(tt.gaseosa.ID)}, "paso": {"1"}}, true)
	n.pedir(http.MethodPost, "/carrito/revisar", url.Values{"nombre": {"Bot"}, "telefono": {"223 555 1234"}, "entrega": {"retiro"}, "pago": {"efectivo"}}, false)

	debeContener(t, "revisar", n.pedir(http.MethodGet, "/carrito/revisar", nil, false).Body.String(),
		`class="cli-trampa" aria-hidden="true"`, `name="sitio_web" tabindex="-1" autocomplete="off"`)

	rec := n.pedir(http.MethodPost, "/pedido", url.Values{campoTrampa: {"https://spam.example"}}, false)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("honeypot: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if c := contarPedidos(t, tt); c != 0 {
		t.Errorf("no tendría que crear el pedido: %d", c)
	}
	if _, hay := n.cookies[cookieCarrito]; !hay {
		t.Error("el carrito queda como estaba")
	}
}

// ---------- 4. origen en el panel ----------

func TestAdmin_RechazaOtroOrigen(t *testing.T) {
	mux, _ := setup(t)
	pedir := func(metodo, origen string, htmx bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(metodo, "/admin/extras", strings.NewReader(url.Values{"nombre": {"Cheddar"}, "precio": {"1000"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origen != "" {
			req.Header.Set("Origin", origen)
		}
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := pedir(http.MethodPost, "https://malo.com", false); rec.Code != http.StatusForbidden {
		t.Errorf("otro origen sin htmx: %d, quiero 403", rec.Code)
	}
	if rec := pedir(http.MethodPost, "https://malo.com", true); rec.Code != http.StatusOK || rec.Header().Get("HX-Redirect") != "/admin" {
		t.Errorf("otro origen con htmx: %d %q", rec.Code, rec.Header().Get("HX-Redirect"))
	}
	if rec := pedir(http.MethodPost, "null", false); rec.Code != http.StatusForbidden {
		t.Errorf("Origin null (iframe sandbox): %d", rec.Code)
	}
	// httptest usa el host example.com.
	if rec := pedir(http.MethodPost, "http://example.com", true); rec.Code == http.StatusForbidden || rec.Header().Get("HX-Redirect") != "" {
		t.Errorf("mismo origen: %d %q", rec.Code, rec.Header().Get("HX-Redirect"))
	}
	if rec := pedir(http.MethodPost, "", true); rec.Code == http.StatusForbidden || rec.Header().Get("HX-Redirect") != "" {
		t.Errorf("sin Origin: %d", rec.Code)
	}
	if rec := pedir(http.MethodGet, "https://malo.com", false); rec.Code == http.StatusForbidden {
		t.Errorf("un GET no se frena: %d", rec.Code)
	}
}

// ---------- 7. token ----------

// Los links nuevos tienen 12 caracteres; los viejos, de 8, siguen andando.
func TestSeguimiento_TokenNuevoYViejo(t *testing.T) {
	tt := setupCliente(t)
	rec := pedirYConfirmar(tt)
	token := strings.TrimPrefix(rec.Header().Get("Location"), "/pedido/")
	if len(token) != 12 {
		t.Errorf("token %q: quiero 12 caracteres", token)
	}
	if _, err := tt.db.Exec(`UPDATE pedido SET token = 'abcd2345' WHERE token = $1`, token); err != nil {
		t.Fatal(err)
	}
	if rec := tt.nav.pedir(http.MethodGet, "/pedido/abcd2345", nil, false); rec.Code != http.StatusOK {
		t.Errorf("link viejo de 8: %d", rec.Code)
	}
}

// ---------- 3. sin eval (para la CSP) ----------

// htmx va con allowEval en false y ningún hx-trigger usa filtros con [ ] (necesitan eval): el Esc
// del modal lo hace panel.js.
func TestSinEval(t *testing.T) {
	mux, _ := setup(t)
	modal := pedirPanel(mux, "/admin/extras/nuevo", true).Body.String()
	debeContener(t, "modal", modal, `hx-trigger="click target:.modal-fondo"`, `class="cerrar"`)
	if strings.Contains(modal, "keyup[") {
		t.Error("el modal no puede usar un filtro de htmx (necesita eval)")
	}
	debeContener(t, "panel", pedirPanel(mux, "/admin/extras", false).Body.String(), `"allowEval":false`)
	tt := setupCliente(t)
	debeContener(t, "web", tt.nav.pedir(http.MethodGet, "/menu", nil, false).Body.String(), `"allowEval":false`)
}
