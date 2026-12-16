package handlers

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	sqlc "forestburger/db/sqlc"
	"forestburger/pedidos"
)

// Varios toques seguidos en el menú, sobre el mismo producto y sobre otros: cada uno sale con la
// cookie que dejó el anterior (es lo que hace la cola de htmx), así que el carrito tiene todos.
func TestToquesRapidos_LleganTodos(t *testing.T) {
	tt := setupCliente(t)
	papas, err := tt.q.CreateProducto(context.Background(), sqlc.CreateProductoParams{Nombre: "Papas Forest", Categoria: "acompañamiento", Precio: "6000"})
	if err != nil {
		t.Fatal(err)
	}
	tocar := func(id int32, paso string) *http.Response {
		return tt.nav.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(id)}, "paso": {paso}}, true).Result()
	}
	for range 5 {
		tocar(tt.gaseosa.ID, "1")
	}
	for range 3 {
		tocar(papas.ID, "1")
	}
	tocar(tt.gaseosa.ID, "-1")

	body := tt.nav.pedir(http.MethodGet, "/menu", nil, false).Body.String()
	debeContener(t, "menú", body,
		`id="rapida-n-`+idTexto(tt.gaseosa.ID)+`" data-n="4"`,
		`id="rapida-n-`+idTexto(papas.ID)+`" data-n="3"`,
		`id="barra-detalle" class="cli-boton-detalle" data-n="7"`,
		"7 productos · $32.000")

	// Un − en 0 no hace nada (el botón está apagado por CSS, pero igual).
	tocar(papas.ID, "-1")
	tocar(papas.ID, "-1")
	tocar(papas.ID, "-1")
	rec := tt.nav.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(papas.ID)}, "paso": {"-1"}}, true)
	debeContener(t, "menos en cero", rec.Body.String(), `data-n="0"`)
	if c := leerCarritoDe(tt.nav); c.cantidadDe(papas.ID) != 0 || c.cantidadDe(tt.gaseosa.ID) != 4 {
		t.Errorf("carrito = %+v", c)
	}
}

// Si el producto se agotó con el menú abierto, el toque no suma y vuelve la fila entera (sin
// botones, con AGOTADO) en lugar del número.
func TestToqueRapido_Agotado(t *testing.T) {
	tt := setupCliente(t)
	tt.q.UpdateDisponibleProducto(context.Background(), sqlc.UpdateDisponibleProductoParams{ID: tt.gaseosa.ID, Disponible: false})
	rec := tt.nav.pedir(http.MethodPost, "/carrito/rapido", url.Values{"producto": {idTexto(tt.gaseosa.ID)}, "paso": {"1"}}, true)
	if rec.Header().Get("HX-Retarget") != "#rapida-"+idTexto(tt.gaseosa.ID) || rec.Header().Get("HX-Reswap") != "outerHTML" {
		t.Errorf("cabeceras = %v", rec.Header())
	}
	body := rec.Body.String()
	debeContener(t, "agotado", body, `id="rapida-`+idTexto(tt.gaseosa.ID)+`"`, "AGOTADO")
	if strings.Contains(body, "<button") {
		t.Error("una fila agotada no tiene botones")
	}
	if c := leerCarritoDe(tt.nav); len(c.Lineas) != 0 {
		t.Errorf("no tendría que sumar nada: %+v", c)
	}
}

func leerCarritoDe(n *navegador) carrito {
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	if c, ok := n.cookies[cookieCarrito]; ok {
		req.AddCookie(c)
	}
	return leerCarrito(req)
}

// La fila de una burger que se puede pedir es un link entero a su pantalla; agotada o con el
// local cerrado, no.
func TestMenu_FilaDeLaBurgerEsUnLink(t *testing.T) {
	tt := setupCliente(t)
	body := tt.nav.pedir(http.MethodGet, "/menu", nil, false).Body.String()
	debeContener(t, "menú", body, `<a href="/menu/`+idTexto(tt.classic.ID)+`" class="cli-fila cli-fila-link" aria-label="Agregar Classic"`)
	if strings.Contains(body, `href="/menu/`+idTexto(tt.bacon.ID)+`"`) {
		t.Error("la burger agotada no tiene que ser un link")
	}
	// htmx sale de la app, con defer.
	debeContener(t, "scripts", body, `<script src="/static/htmx.min.js?v=`, `" defer></script>`)
	if strings.Contains(body, "unpkg") {
		t.Error("htmx ya no se carga de unpkg")
	}

	tt.q.SetLocalAbierto(context.Background(), false)
	body = tt.nav.pedir(http.MethodGet, "/menu", nil, false).Body.String()
	if strings.Contains(body, `href="/menu/`+idTexto(tt.classic.ID)+`"`) {
		t.Error("con el local cerrado la fila no es un link")
	}
}

// El seguimiento pregunta cada 15 segundos con el estado que se ve: si sigue igual, 204 (una sola
// consulta, nada que cambiar). Si cambió, llega el cuerpo entero con las acciones al día: el botón
// único de comprobante y ubicación (delivery por transferencia) sigue mientras el pedido está en
// curso y desaparece al cancelar.
func TestSeguimiento_ChequeoDeEstado(t *testing.T) {
	tt := setupCliente(t)
	ctx := context.Background()
	p, err := pedidos.Crear(ctx, tt.db, pedidos.NuevoPedido{Cliente: "Ulises", Telefono: "2235551234", Origen: pedidos.OrigenWeb, Entrega: pedidos.EntregaDelivery, Direccion: "Colón 1234", Pago: pedidos.PagoTransferencia,
		Items: []pedidos.NuevoItem{{ProductoID: tt.classic.ID, Tamano: pedidos.TamanoSimple, Cantidad: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	ruta := "/pedido/" + p.Token
	chequear := func(visto string) *http.Response {
		return tt.nav.pedir(http.MethodGet, ruta+"/estado?estado="+visto, nil, true).Result()
	}
	cuerpo := func(r *http.Response) string {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				return b.String()
			}
		}
	}

	body := tt.nav.pedir(http.MethodGet, ruta, nil, false).Body.String()
	debeContener(t, "pendiente", body, `id="seguimiento"`, `hx-get="/pedido/`+p.Token+`/estado?estado=pendiente"`, `hx-target="#seguimiento"`,
		"MANDAR COMPROBANTE Y UBICACIÓN", "AHORA", `href="#pago"`, "Transferí $16.000 y mandanos el comprobante y tu ubicación")

	if r := chequear(pedidos.EstadoPendiente); r.StatusCode != http.StatusNoContent || cuerpo(r) != "" {
		t.Errorf("sin cambios: %d, quiero 204 vacío", r.StatusCode)
	}

	pedidos.CambiarEstado(ctx, tt.db, p.ID, pedidos.AccionConfirmar, 30)
	r := chequear(pedidos.EstadoPendiente)
	body = cuerpo(r)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("con cambios: %d", r.StatusCode)
	}
	debeContener(t, "confirmado", body, `<main id="seguimiento"`, "¡Confirmado!", "LLEGA APROX.", "estado=confirmado", "MANDAR COMPROBANTE Y UBICACIÓN")
	if r := chequear(pedidos.EstadoConfirmado); r.StatusCode != http.StatusNoContent {
		t.Errorf("confirmado sin cambios: %d", r.StatusCode)
	}

	pedidos.CambiarEstado(ctx, tt.db, p.ID, pedidos.AccionEnCamino, 0)
	body = cuerpo(chequear(pedidos.EstadoConfirmado))
	debeContener(t, "en camino", body, "Tu pedido está en camino", "LLEGA APROX.", "MANDAR COMPROBANTE Y UBICACIÓN")

	pedidos.CambiarEstado(ctx, tt.db, p.ID, pedidos.AccionCancelar, 0)
	body = cuerpo(chequear(pedidos.EstadoEnCamino))
	debeContener(t, "cancelado", body, "Se canceló tu pedido")
	for _, no := range []string{"PAGO", "MANDAR COMPROBANTE", "UBICACIÓN", "every 15s", "AHORA"} {
		if strings.Contains(body, no) {
			t.Errorf("cancelado: sobra %q", no)
		}
	}

	// Una página abierta antes de esta versión (pregunta sin el estado): se recarga.
	if r := tt.nav.pedir(http.MethodGet, ruta+"/estado", nil, true); r.Header().Get("HX-Refresh") != "true" {
		t.Errorf("sin estado: cabeceras %v", r.Header())
	}
	if r := tt.nav.pedir(http.MethodGet, "/pedido/noexiste/estado?estado=pendiente", nil, true); r.Code != http.StatusNotFound {
		t.Errorf("pedido inexistente: %d", r.Code)
	}
}

func TestProximoPaso(t *testing.T) {
	casos := []struct {
		estado, pago, entrega string
		texto, ancla          string
	}{
		{pedidos.EstadoPendiente, pedidos.PagoTransferencia, pedidos.EntregaDelivery, "Transferí $19.500 y mandanos el comprobante y tu ubicación por WhatsApp.", "#pago"},
		{pedidos.EstadoEnCamino, pedidos.PagoTransferencia, pedidos.EntregaDelivery, "Transferí $19.500 y mandanos el comprobante y tu ubicación por WhatsApp.", "#pago"},
		{pedidos.EstadoConfirmado, pedidos.PagoTransferencia, pedidos.EntregaRetiro, "Transferí $19.500 y mandanos el comprobante por WhatsApp.", "#pago"},
		{pedidos.EstadoPendiente, pedidos.PagoEfectivo, pedidos.EntregaDelivery, "Mandanos tu ubicación por WhatsApp.", "#ubicacion"},
		{pedidos.EstadoEnCamino, pedidos.PagoEfectivo, pedidos.EntregaDelivery, "Tené listos $19.500 en efectivo.", ""},
		{pedidos.EstadoListo, pedidos.PagoEfectivo, pedidos.EntregaRetiro, "Pasá a retirarlo y llevá $19.500 en efectivo.", ""},
		{pedidos.EstadoListo, pedidos.PagoTransferencia, pedidos.EntregaRetiro, "Pasá a retirarlo.", ""},
		{pedidos.EstadoConfirmado, pedidos.PagoEfectivo, pedidos.EntregaRetiro, "", ""},
		{pedidos.EstadoEntregado, pedidos.PagoTransferencia, pedidos.EntregaDelivery, "", ""},
		{pedidos.EstadoCancelado, pedidos.PagoTransferencia, pedidos.EntregaDelivery, "", ""},
	}
	for _, c := range casos {
		p := sqlc.Pedido{Estado: c.estado, Pago: c.pago, Entrega: c.entrega, Total: "19500.00", Direccion: "Colón 1234"}
		texto, ancla := proximoPaso(p)
		if texto != c.texto || ancla != c.ancla {
			t.Errorf("%s/%s/%s = %q %q; quiero %q %q", c.estado, c.pago, c.entrega, texto, ancla, c.texto, c.ancla)
		}
	}
}
