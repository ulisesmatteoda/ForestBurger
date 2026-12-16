package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sqlc "forestburger/db/sqlc"
	"forestburger/internal/basetest"
	"forestburger/internal/medir"
	"forestburger/pedidos"
)

// TestMedirCarrito mide cuántas idas y vueltas a la base y cuánto tiempo lleva cada interacción
// del cliente, con un retardo por ida como el de staging (MEDIR_LATENCIA_MS, 5 ms por defecto).
// Es opcional: MEDIR_CARRITO=1 go test ./handlers -run MedirCarrito -v
func TestMedirCarrito(t *testing.T) {
	if os.Getenv("MEDIR_CARRITO") == "" {
		t.Skip("medición opcional: MEDIR_CARRITO=1")
	}
	latencia := 5 * time.Millisecond
	if ms, err := strconv.Atoi(os.Getenv("MEDIR_LATENCIA_MS")); err == nil {
		latencia = time.Duration(ms) * time.Millisecond
	}
	tt := setupCliente(t)
	ctx := context.Background()
	crear := func(nombre, cat, precio string) sqlc.Producto {
		p, err := tt.q.CreateProducto(ctx, sqlc.CreateProductoParams{Nombre: nombre, Categoria: cat, Precio: precio})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	papas := crear("Papas Forest", "acompañamiento", "6000")
	agua := crear("Agua", "bebida", "2500")
	panceta := crearExtra(t, tt.q, "Panceta", "1500", true)
	combo, err := tt.q.CreatePromo(ctx, sqlc.CreatePromoParams{Nombre: "Combo", Precio: "18000", Cantidad: 1, Tamano: "simple", Dias: []int32{0, 1, 2, 3, 4, 5, 6}, Activa: true, CantidadBebidas: 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int32{tt.classic.ID, tt.gaseosa.ID, agua.ID} {
		tt.q.AddProductoAPromo(ctx, sqlc.AddProductoAPromoParams{PromoID: combo.ID, ProductoID: id})
	}

	ped, err := pedidos.Crear(ctx, tt.db, pedidos.NuevoPedido{Cliente: "Ulises", Telefono: "2235551234", Origen: pedidos.OrigenWeb, Entrega: pedidos.EntregaDelivery, Direccion: "Colón 1234", Pago: pedidos.PagoTransferencia,
		Items: []pedidos.NuevoItem{{ProductoID: tt.classic.ID, Tamano: pedidos.TamanoSimple, Cantidad: 1}}})
	if err != nil {
		t.Fatal(err)
	}

	// La app, conectada a la base a través del proxy.
	proxy, dsn, err := medir.NuevoProxy(basetest.DSN(), latencia)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Cerrar()
	lejos, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer lejos.Close()
	api := NewAPI(lejos)
	api.dirFotos = t.TempDir()
	mux := http.NewServeMux()
	api.Rutas(mux)

	cookieDe := func(c carrito) *http.Cookie {
		rec := httptest.NewRecorder()
		guardarCarrito(rec, c)
		return rec.Result().Cookies()[0]
	}
	grande := carrito{Lineas: []lineaCarrito{
		{Producto: tt.classic.ID, Tamano: "simple", Cantidad: 1},
		{Producto: tt.classic.ID, Tamano: "doble", Cantidad: 2, Extras: []extraCarrito{{ID: tt.cheddar.ID, Cantidad: 1}}},
		{Producto: tt.classic.ID, Tamano: "doble", Cantidad: 1, Extras: []extraCarrito{{ID: tt.cheddar.ID, Cantidad: 2}, {ID: panceta.ID, Cantidad: 1}}},
		{Producto: tt.classic.ID, Tamano: "simple", Cantidad: 1, Aclaraciones: "sin cebolla"},
		{Producto: tt.classic.ID, Tamano: "simple", Cantidad: 1, Extras: []extraCarrito{{ID: panceta.ID, Cantidad: 1}}},
		{Producto: tt.classic.ID, Tamano: "doble", Cantidad: 1, Aclaraciones: "bien cocida"},
		{Producto: papas.ID, Tamano: "simple", Cantidad: 2},
		{Producto: agua.ID, Tamano: "simple", Cantidad: 1},
		{Producto: tt.gaseosa.ID, Tamano: "simple", Cantidad: 3},
		{Promo: combo.ID, Cantidad: 1, Elegidas: []elegidaCarrito{{Producto: tt.classic.ID, Tamano: "simple", Extras: []int32{tt.cheddar.ID}}}, Bebidas: []int32{tt.gaseosa.ID, agua.ID}},
	}}

	type caso struct {
		nombre  string
		metodo  string
		ruta    string
		form    url.Values
		carrito *carrito
	}
	idClassic := fmt.Sprint(tt.classic.ID)
	casos := []caso{
		{"simple · abrir burger", http.MethodGet, "/menu/" + idClassic, nil, nil},
		{"simple · sumar un extra", http.MethodPost, "/menu/" + idClassic + "/armar", url.Values{"producto": {idClassic}, "tamano": {"simple"}, "cantidad": {"1"}, "extra_" + fmt.Sprint(tt.cheddar.ID): {"0"}, "extra": {fmt.Sprint(tt.cheddar.ID)}, "paso": {"1"}}, nil},
		{"simple · + bebida (carrito vacío)", http.MethodPost, "/carrito/rapido", url.Values{"producto": {fmt.Sprint(tt.gaseosa.ID)}, "paso": {"1"}}, nil},
		{"simple · menú", http.MethodGet, "/menu", nil, nil},
		{"grande · ver carrito (10 líneas)", http.MethodGet, "/carrito", nil, &grande},
		{"grande · + bebida (10 líneas)", http.MethodPost, "/carrito/rapido", url.Values{"producto": {fmt.Sprint(papas.ID)}, "paso": {"1"}}, &grande},
		{"grande · menú (10 líneas)", http.MethodGet, "/menu", nil, &grande},
		{"seguimiento · chequeo sin cambios", http.MethodGet, "/pedido/" + ped.Token + "/estado?estado=pendiente", nil, nil},
		{"seguimiento · página", http.MethodGet, "/pedido/" + ped.Token, nil, nil},
	}
	const vueltas = 20
	t.Logf("retardo por ida: %v", latencia)
	t.Logf("%-36s %8s %10s %10s", "interacción", "idas", "promedio", "p95")
	for _, c := range casos {
		pedir := func() int {
			var req *http.Request
			if c.form != nil {
				req = httptest.NewRequest(c.metodo, c.ruta, strings.NewReader(c.form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			} else {
				req = httptest.NewRequest(c.metodo, c.ruta, nil)
			}
			req.Header.Set("HX-Request", "true")
			if c.carrito != nil {
				req.AddCookie(cookieDe(*c.carrito))
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			return rec.Code
		}
		if code := pedir(); code >= 400 { // calienta las conexiones
			t.Fatalf("%s: %d", c.nombre, code)
		}
		var tiempos []time.Duration
		var idas int64
		for range vueltas {
			proxy.Reiniciar()
			inicio := time.Now()
			pedir()
			tiempos = append(tiempos, time.Since(inicio))
			idas += proxy.Idas()
		}
		slices.Sort(tiempos)
		var suma time.Duration
		for _, d := range tiempos {
			suma += d
		}
		t.Logf("%-36s %8.1f %10v %10v", c.nombre, float64(idas)/vueltas, (suma / vueltas).Round(100*time.Microsecond), tiempos[vueltas*95/100-1].Round(100*time.Microsecond))
	}
}
