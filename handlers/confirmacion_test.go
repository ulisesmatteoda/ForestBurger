package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	sqlc "forestburger/db/sqlc"
)

// Tests de la confirmación (ver handlers/confirmacion.go): que un doble clic, dos pestañas o un
// reintento no generen pedidos de más, y que un cambio de precio no pase sin aviso.

// prepararRevision arma un pedido (una gaseosa de $3.500, retiro) hasta "Revisá tu pedido".
func prepararRevision(tt tiendaTest) {
	n := tt.nav
	n.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(tt.gaseosa.ID)}, "paso": {"1"}}, true)
	n.pedir(http.MethodPost, "/carrito/revisar", url.Values{"nombre": {"Ulises"}, "telefono": {"223 555 1234"}, "entrega": {"retiro"}, "pago": {"efectivo"}}, false)
}

// cookiesDe guarda las cookies del navegador en un momento dado: dos envíos "a la vez" (un doble
// clic) salen los dos con las mismas cookies, aunque la respuesta del primero las cambie.
func cookiesDe(n *navegador) map[string]*http.Cookie { return maps.Clone(n.cookies) }

func confirmarCon(n *navegador, f url.Values, cookies map[string]*http.Cookie) *http.Response {
	n.cookies = maps.Clone(cookies)
	return n.pedir(http.MethodPost, "/pedido", f, false).Result()
}

// Doble clic: los dos envíos salen con el mismo form y las mismas cookies. Entra un solo pedido y
// los dos van al mismo seguimiento.
func TestConfirmar_DobleEnvio(t *testing.T) {
	tt := setupCliente(t)
	prepararRevision(tt)
	f, antes := tt.nav.formRevision(), cookiesDe(tt.nav)
	primero := confirmarCon(tt.nav, f, antes)
	segundo := confirmarCon(tt.nav, f, antes)
	destino := primero.Header.Get("Location")
	if !strings.HasPrefix(destino, "/pedido/") || segundo.Header.Get("Location") != destino {
		t.Errorf("los dos tendrían que ir al mismo seguimiento: %q y %q", destino, segundo.Header.Get("Location"))
	}
	if c := contarPedidos(t, tt); c != 1 {
		t.Errorf("pedidos = %d, quiero 1", c)
	}
	// El segundo envío todavía tenía el carrito de ese pedido: se vacía.
	if _, hay := tt.nav.cookies[cookieCarrito]; hay {
		t.Error("el carrito de un pedido ya recibido tendría que vaciarse")
	}
}

// El mismo carrito en dos pestañas (o recargar la revisión): la misma clave, un solo pedido.
func TestConfirmar_DosPestanasMismoCarrito(t *testing.T) {
	tt := setupCliente(t)
	prepararRevision(tt)
	pestana1 := tt.nav.formRevision()
	pestana2 := tt.nav.formRevision()
	if pestana1.Get("clave") == "" || pestana1.Get("clave") != pestana2.Get("clave") {
		t.Fatalf("las dos pestañas tendrían que tener la misma clave: %q y %q", pestana1.Get("clave"), pestana2.Get("clave"))
	}
	cookies := cookiesDe(tt.nav)
	uno := confirmarCon(tt.nav, pestana1, cookies)
	dos := confirmarCon(tt.nav, pestana2, cookies)
	if uno.Header.Get("Location") != dos.Header.Get("Location") || !strings.HasPrefix(uno.Header.Get("Location"), "/pedido/") {
		t.Errorf("las dos pestañas tendrían que ir al mismo pedido: %q y %q", uno.Header.Get("Location"), dos.Header.Get("Location"))
	}
	if c := contarPedidos(t, tt); c != 1 {
		t.Errorf("pedidos = %d, quiero 1", c)
	}
}

// Un reintento viejo, cuando el cliente ya está armando otro pedido: recibe el link del primero y
// no pierde lo que está armando.
func TestConfirmar_ReintentoViejoNoBorraElCarritoNuevo(t *testing.T) {
	tt := setupCliente(t)
	n := tt.nav
	prepararRevision(tt)
	formA := n.formRevision()
	recA := n.pedir(http.MethodPost, "/pedido", formA, false)
	linkA := recA.Header().Get("Location")
	if !strings.HasPrefix(linkA, "/pedido/") {
		t.Fatalf("el primer pedido: %d %s", recA.Code, linkA)
	}
	// Otro pedido: una Classic.
	n.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(tt.classic.ID)}, "paso": {"1"}}, true)
	carritoNuevo := n.cookies[cookieCarrito]
	if carritoNuevo == nil {
		t.Fatal("el carrito nuevo tendría que estar en la cookie")
	}

	rec := n.pedir(http.MethodPost, "/pedido", formA, false)
	if rec.Header().Get("Location") != linkA {
		t.Errorf("el reintento tendría que ir al seguimiento del primero (%s), fue a %q", linkA, rec.Header().Get("Location"))
	}
	if c := n.cookies[cookieCarrito]; c == nil || c.Value != carritoNuevo.Value {
		t.Error("el reintento no tendría que tocar el carrito nuevo")
	}
	if c := contarPedidos(t, tt); c != 1 {
		t.Errorf("pedidos = %d, quiero 1", c)
	}
}

// Un reintento después de que el local cerró: recibe el mismo link, no un error ni otro pedido.
func TestConfirmar_ReintentoDespuesDelCierre(t *testing.T) {
	tt := setupCliente(t)
	prepararRevision(tt)
	f, cookies := tt.nav.formRevision(), cookiesDe(tt.nav)
	primero := confirmarCon(tt.nav, f, cookies)
	if _, err := tt.q.SetLocalAbierto(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	reintento := confirmarCon(tt.nav, f, cookies)
	if l := primero.Header.Get("Location"); !strings.HasPrefix(l, "/pedido/") || reintento.Header.Get("Location") != l {
		t.Errorf("el reintento tendría que ir al mismo seguimiento: %q y %q", l, reintento.Header.Get("Location"))
	}
	if c := contarPedidos(t, tt); c != 1 {
		t.Errorf("pedidos = %d, quiero 1", c)
	}
}

// Una pestaña vieja: el cliente cambió el carrito en otra pestaña después de abrir la revisión. El
// form viejo vuelve a revisión (sin pedido); desde la revisión nueva se guarda lo nuevo.
func TestConfirmar_PestanaViejaVuelveARevision(t *testing.T) {
	tt := setupCliente(t)
	n := tt.nav
	prepararRevision(tt)
	viejo := n.formRevision()
	n.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(tt.gaseosa.ID)}, "paso": {"1"}}, true) // otra gaseosa

	rec := n.pedir(http.MethodPost, "/pedido", viejo, false)
	if rec.Header().Get("Location") != "/carrito/revisar?cambio=1" {
		t.Fatalf("el form viejo tendría que volver a revisión, fue a %q", rec.Header().Get("Location"))
	}
	if c := contarPedidos(t, tt); c != 0 {
		t.Errorf("el form viejo no tendría que guardar nada: %d", c)
	}
	body := n.pedir(http.MethodGet, "/carrito/revisar?cambio=1", nil, false).Body.String()
	debeContener(t, "revisión de nuevo", body, "Cambiaste tu pedido mientras lo revisabas", "$7.000")

	nuevo := n.formRevision()
	if nuevo.Get("huella") == viejo.Get("huella") || nuevo.Get("clave") == viejo.Get("clave") {
		t.Error("con otro carrito tendría que haber otra huella y otra clave")
	}
	rec = n.pedir(http.MethodPost, "/pedido", nuevo, false)
	if !strings.HasPrefix(rec.Header().Get("Location"), "/pedido/") {
		t.Fatalf("desde la revisión nueva: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	p, _ := tt.q.GetPedidoPorToken(context.Background(), strings.TrimPrefix(rec.Header().Get("Location"), "/pedido/"))
	if p.Total != "7000.00" {
		t.Errorf("se tendría que guardar el carrito nuevo (2 gaseosas): %s", p.Total)
	}
}

// Los datos de entrada se validan al confirmar, aunque la huella coincida (una cookie tocada a
// mano con un teléfono inválido).
func TestConfirmar_ValidaLosDatos(t *testing.T) {
	tt := setupCliente(t)
	n := tt.nav
	c := carrito{Lineas: []lineaCarrito{{Producto: tt.gaseosa.ID, Tamano: "simple", Cantidad: 1}}}
	d := datosCliente{Nombre: "Ulises", Telefono: "12", Entrega: "retiro", Pago: "efectivo"}
	n.cookies[cookieCarrito] = cookieJSON(cookieCarrito, c)
	n.cookies[cookieDatos] = cookieJSON(cookieDatos, d)
	f := url.Values{"clave": {"x"}, "huella": {huellaPedido(c, d)}, "total": {"3500.00"}}
	rec := n.pedir(http.MethodPost, "/pedido", f, false)
	if rec.Header().Get("Location") != "/carrito" {
		t.Errorf("con un teléfono inválido tendría que volver al carrito, fue a %q", rec.Header().Get("Location"))
	}
	if c := contarPedidos(t, tt); c != 0 {
		t.Errorf("no tendría que guardar nada: %d", c)
	}
}

// El precio cambia entre la revisión y la confirmación: vuelve "Revisá tu pedido" con el total
// nuevo (el mismo del aviso y del botón), sin pedido. Al confirmar de nuevo, se guarda.
func TestConfirmar_CambioDePrecio(t *testing.T) {
	tt := setupCliente(t)
	n := tt.nav
	prepararRevision(tt)
	f := n.formRevision()
	if f.Get("total") != "3500.00" {
		t.Fatalf("total del form = %q", f.Get("total"))
	}
	if _, err := tt.q.UpdateProductoAPI(context.Background(), sqlc.UpdateProductoAPIParams{ID: tt.gaseosa.ID, Nombre: "Gaseosa lata", Categoria: "bebida", Precio: "4000"}); err != nil {
		t.Fatal(err)
	}
	rec := n.pedir(http.MethodPost, "/pedido", f, false)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, quiero 200 con la revisión", rec.Code)
	}
	debeContener(t, "aviso", body, "Mientras confirmabas cambió un precio: el total ahora es $4.000", `name="total" value="4000.00"`, "CONFIRMAR PEDIDO")
	if c := contarPedidos(t, tt); c != 0 {
		t.Errorf("no tendría que guardar con el precio viejo: %d", c)
	}

	otra := url.Values{}
	for _, m := range camposConfirmar.FindAllStringSubmatch(body, -1) {
		otra.Set(m[1], m[2])
	}
	rec = n.pedir(http.MethodPost, "/pedido", otra, false)
	if !strings.HasPrefix(rec.Header().Get("Location"), "/pedido/") {
		t.Fatalf("al confirmar de nuevo: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if p, _ := tt.q.GetPedidoPorToken(context.Background(), strings.TrimPrefix(rec.Header().Get("Location"), "/pedido/")); p.Total != "4000.00" {
		t.Errorf("total guardado = %s", p.Total)
	}
}

// El local cierra entre la revisión y la confirmación: lo decide Crear adentro, con aviso.
func TestConfirmar_LocalCierraEnElMedio(t *testing.T) {
	tt := setupCliente(t)
	prepararRevision(tt)
	f := tt.nav.formRevision()
	if _, err := tt.q.SetLocalAbierto(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	rec := tt.nav.pedir(http.MethodPost, "/pedido", f, false)
	debeContener(t, "cerrado", rec.Body.String(), "Ahora estamos cerrados")
	if c := contarPedidos(t, tt); c != 0 {
		t.Errorf("no tendría que guardar nada: %d", c)
	}
}

// cookieJSON arma una cookie como las de guardarCookieJSON (para tocarla "a mano" en un test).
func cookieJSON(nombre string, valor any) *http.Cookie {
	crudo, _ := json.Marshal(valor)
	return &http.Cookie{Name: nombre, Value: base64.RawURLEncoding.EncodeToString(crudo)}
}
