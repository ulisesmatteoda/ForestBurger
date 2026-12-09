package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	sqlc "forestburger/db/sqlc"
	"forestburger/pedidos"
	"forestburger/promos"
	"forestburger/views"
)

// "Armá tu promo" (Figma 2b y 2c): el cliente elige las hamburguesas de la promo (puede repetir),
// el tamaño de cada una si la promo es a elección, y sus extras; y, si la promo trae, sus bebidas
// (también puede repetir). Lo elegido viaja oculto en el form (slot_N_producto, slot_N_tamano,
// slot_N_extras y bebida_N) y cada toque pide el form recalculado. Al
// agregarla, va al carrito como un renglón; el precio lo pone pedidos (el de la promo más los
// extras).

const maxSlots = 10

// PromoArmar: GET /promo/{id}
func (a *API) PromoArmar(w http.ResponseWriter, r *http.Request) {
	a.responderPromo(w, r, nil, nil, false)
}

// ArmarPromo: POST /promo/{id}/armar (accion: mas, menos, tamano, extra)
func (a *API) ArmarPromo(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Formulario inválido", http.StatusBadRequest)
		return
	}
	a.responderPromo(w, r, slotsDeForm(r), bebidasDeForm(r), true)
}

// AgregarPromo: POST /carrito/promo
// Suma la promo armada al carrito (si está completa y se puede pedir) y vuelve al menú.
func (a *API) AgregarPromo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Formulario inválido", http.StatusBadRequest)
		return
	}
	id, _ := strconv.Atoi(r.FormValue("promo"))
	l := lineaCarrito{Promo: int32(id), Tamano: pedidos.TamanoSimple, Cantidad: 1, Elegidas: slotsDeForm(r), Bebidas: bebidasDeForm(r)}
	abierto, _, _, err := a.estadoLocal(ctx)
	if err != nil {
		http.Error(w, "No se pudo guardar", http.StatusInternalServerError)
		return
	}
	if _, err := pedidos.CalcularPresupuesto(ctx, a.db, pedidos.NuevoPedido{Items: []pedidos.NuevoItem{l.nuevoItem()}}); abierto && err == nil {
		c := leerCarrito(r)
		c.agregar(l)
		guardarCarrito(w, c)
	}
	http.Redirect(w, r, "/menu", http.StatusSeeOther)
}

// responderPromo arma la pantalla. slots y bebidas son lo elegido hasta ahora (nil al entrar); con
// armar, se aplica la acción del botón tocado y se devuelve solo el form.
func (a *API) responderPromo(w http.ResponseWriter, r *http.Request, slots []elegidaCarrito, bebidas []int32, armar bool) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	pr, err := a.q.GetPromo(ctx, id)
	hoy := int32(time.Now().In(pedidos.Zona).Weekday())
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!pr.Activa || !slices.Contains(pr.Dias, hoy))) {
		http.Redirect(w, r, "/menu", http.StatusSeeOther) // ya no está, o no es de hoy
		return
	}
	if err != nil {
		http.Error(w, "No se pudo cargar la promo", http.StatusInternalServerError)
		return
	}
	opciones, opcionesBebida, extras, err := a.opcionesPromo(ctx, pr.ID)
	if err != nil {
		http.Error(w, "No se pudo cargar la promo", http.StatusInternalServerError)
		return
	}
	abierto, _, _, err := a.estadoLocal(ctx)
	if err != nil {
		http.Error(w, "No se pudo cargar la promo", http.StatusInternalServerError)
		return
	}
	if armar {
		slots, bebidas = aplicarAccionPromo(r, pr, slots, bebidas, opciones, opcionesBebida, extras)
	}
	v := vistaPromo(pr, slots, bebidas, opciones, opcionesBebida, extras)
	v.Abierto = abierto
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if armar {
		views.FormPromoArmar(v).Render(ctx, w)
		return
	}
	views.PromoArmarPage(v).Render(ctx, w)
}

// opcionesPromo trae las hamburguesas y las bebidas de la promo (por nombre) y los extras
// disponibles.
func (a *API) opcionesPromo(ctx context.Context, promoID int32) (hamburguesas, bebidas []sqlc.Producto, extras []sqlc.Extra, err error) {
	ids, err := a.q.ListProductosDePromo(ctx, promoID)
	if err != nil {
		return nil, nil, nil, err
	}
	todos, err := a.q.ListProductos(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, p := range todos {
		switch {
		case !slices.Contains(ids, p.ID):
		case p.Categoria == pedidos.CategoriaBebida:
			bebidas = append(bebidas, p)
		default:
			hamburguesas = append(hamburguesas, p)
		}
	}
	porNombre := func(x, y sqlc.Producto) int { return strings.Compare(x.Nombre, y.Nombre) }
	slices.SortFunc(hamburguesas, porNombre)
	slices.SortFunc(bebidas, porNombre)
	lista, err := a.q.ListExtras(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, e := range lista {
		if e.Disponible {
			extras = append(extras, e)
		}
	}
	return hamburguesas, bebidas, extras, nil
}

// bebidasDeForm lee las bebidas elegidas del form (bebida_0, bebida_1…), ordenadas: así la misma
// combinación es el mismo renglón del carrito.
func bebidasDeForm(r *http.Request) []int32 {
	var bebidas []int32
	for i := 0; i < maxSlots; i++ {
		b, err := strconv.Atoi(r.FormValue(fmt.Sprintf("bebida_%d", i)))
		if err != nil {
			break
		}
		bebidas = append(bebidas, int32(b))
	}
	slices.Sort(bebidas)
	return bebidas
}

// slotsDeForm lee las hamburguesas elegidas del form (slot_0_…, slot_1_…).
func slotsDeForm(r *http.Request) []elegidaCarrito {
	var slots []elegidaCarrito
	for i := 0; i < maxSlots; i++ {
		p, err := strconv.Atoi(r.FormValue(fmt.Sprintf("slot_%d_producto", i)))
		if err != nil {
			break
		}
		s := elegidaCarrito{Producto: int32(p), Tamano: r.FormValue(fmt.Sprintf("slot_%d_tamano", i))}
		for _, t := range strings.Split(r.FormValue(fmt.Sprintf("slot_%d_extras", i)), ",") {
			if e, err := strconv.Atoi(t); err == nil && !slices.Contains(s.Extras, int32(e)) {
				s.Extras = append(s.Extras, int32(e))
			}
		}
		slices.Sort(s.Extras)
		slots = append(slots, s)
	}
	return slots
}

// aplicarAccionPromo aplica el botón tocado: sumar o sacar una hamburguesa o una bebida, cambiar el
// tamaño de una hamburguesa (si la promo es a elección) o prender/apagar un extra.
func aplicarAccionPromo(r *http.Request, pr sqlc.Promo, slots []elegidaCarrito, bebidas []int32, opciones, opcionesBebida []sqlc.Producto, extras []sqlc.Extra) ([]elegidaCarrito, []int32) {
	producto, _ := strconv.Atoi(r.FormValue("producto"))
	i, _ := strconv.Atoi(r.FormValue("i"))
	buscar := func(id int32) (sqlc.Producto, bool) {
		for _, o := range opciones {
			if o.ID == id {
				return o, true
			}
		}
		return sqlc.Producto{}, false
	}
	switch r.FormValue("accion") {
	case "mas_bebida":
		for _, b := range opcionesBebida {
			if b.ID == int32(producto) && b.Disponible && len(bebidas) < int(pr.CantidadBebidas) {
				bebidas = append(bebidas, b.ID)
				slices.Sort(bebidas)
			}
		}
	case "menos_bebida":
		if j := slices.Index(bebidas, int32(producto)); j >= 0 {
			bebidas = slices.Delete(bebidas, j, j+1)
		}
	case "mas":
		if p, ok := buscar(int32(producto)); ok && p.Disponible && len(slots) < int(pr.Cantidad) {
			slots = append(slots, elegidaCarrito{Producto: p.ID, Tamano: tamanoInicial(pr)})
		}
	case "menos":
		for j := len(slots) - 1; j >= 0; j-- {
			if slots[j].Producto == int32(producto) {
				slots = slices.Delete(slots, j, j+1)
				break
			}
		}
	case "tamano":
		t := r.FormValue("t")
		if i >= 0 && i < len(slots) && pr.Tamano == "cliente" && (t == pedidos.TamanoSimple || t == pedidos.TamanoDoble) {
			if p, ok := buscar(slots[i].Producto); ok && (t == pedidos.TamanoSimple || p.PrecioDoble.Valid) {
				slots[i].Tamano = t
			}
		}
	case "extra":
		e, _ := strconv.Atoi(r.FormValue("extra"))
		if i >= 0 && i < len(slots) && slices.ContainsFunc(extras, func(x sqlc.Extra) bool { return x.ID == int32(e) }) {
			if j := slices.Index(slots[i].Extras, int32(e)); j >= 0 {
				slots[i].Extras = slices.Delete(slots[i].Extras, j, j+1)
			} else {
				slots[i].Extras = append(slots[i].Extras, int32(e))
				slices.Sort(slots[i].Extras)
			}
		}
	}
	return slots, bebidas
}

// tamanoInicial: el de la promo, o simple si el cliente elige.
func tamanoInicial(pr sqlc.Promo) string {
	if pr.Tamano == pedidos.TamanoDoble {
		return pedidos.TamanoDoble
	}
	return pedidos.TamanoSimple
}

// vistaPromo arma la pantalla con lo elegido: cuántas de cada una, cada hamburguesa con su tamaño
// y extras, las bebidas, y el total (el precio de la promo más los extras).
func vistaPromo(pr sqlc.Promo, slots []elegidaCarrito, bebidas []int32, opciones, opcionesBebida []sqlc.Producto, extras []sqlc.Extra) views.VistaPromoArmar {
	v := views.VistaPromoArmar{
		ID: pr.ID, Nombre: pr.Nombre, Foto: pr.ImagenUrl.String, Precio: pr.Precio,
		Cantidad: int(pr.Cantidad), Elegidas: len(slots), ElegirTamano: pr.Tamano == "cliente",
		CantidadBebidas: int(pr.CantidadBebidas), BebidasElegidas: len(bebidas), Bebidas: bebidas,
		Texto: textoArmarPromo(pr),
	}
	nombreBebida := map[int32]string{}
	for _, b := range opcionesBebida {
		nombreBebida[b.ID] = b.Nombre
		v.OpcionesBebida = append(v.OpcionesBebida, views.OpcionPromo{ID: b.ID, Nombre: b.Nombre, Descripcion: b.Descripcion.String,
			Cuantas: cuantasVeces(bebidas, b.ID), Agotado: !b.Disponible})
	}
	for _, id := range bebidas {
		if nombre, ok := nombreBebida[id]; ok {
			v.NombresBebidas = append(v.NombresBebidas, nombre)
		}
	}
	porID := map[int32]sqlc.Producto{}
	for _, o := range opciones {
		porID[o.ID] = o
		cuantas := 0
		for _, s := range slots {
			if s.Producto == o.ID {
				cuantas++
			}
		}
		v.Opciones = append(v.Opciones, views.OpcionPromo{ID: o.ID, Nombre: o.Nombre, Descripcion: o.Descripcion.String, Cuantas: cuantas, Agotado: !o.Disponible})
	}
	precio, _ := pedidos.CentavosDe(pr.Precio)
	var extrasTotal pedidos.Centavos
	for _, s := range slots {
		p := porID[s.Producto]
		sv := views.SlotPromo{Producto: s.Producto, Nombre: p.Nombre, Tamano: s.Tamano, TieneDoble: p.PrecioDoble.Valid}
		if sv.Tamano == "" {
			sv.Tamano = tamanoInicial(pr)
		}
		var suma pedidos.Centavos
		var ids []string
		for _, e := range extras {
			activo := slices.Contains(s.Extras, e.ID)
			sv.Extras = append(sv.Extras, views.ExtraSlot{ID: e.ID, Nombre: e.Nombre, Precio: e.Precio, Activo: activo})
			if activo {
				pe, _ := pedidos.CentavosDe(e.Precio)
				suma += pe
				ids = append(ids, strconv.Itoa(int(e.ID)))
			}
		}
		sv.ExtrasIDs = strings.Join(ids, ",")
		if suma > 0 {
			sv.ExtrasTotal = suma.Texto()
		}
		extrasTotal += suma
		v.Slots = append(v.Slots, sv)
	}
	if extrasTotal > 0 {
		v.ExtrasTotal = extrasTotal.Texto()
	}
	v.Total = (precio + extrasTotal).Texto()
	return v
}

func cuantasVeces(ids []int32, id int32) int {
	n := 0
	for _, x := range ids {
		if x == id {
			n++
		}
	}
	return n
}

// textoArmarPromo: "Elegí 2 hamburguesas simples. Podés repetir la misma." / "Elegí 2
// hamburguesas, simples o dobles, y 2 bebidas: el precio es el mismo. Podés repetir la misma."
func textoArmarPromo(pr sqlc.Promo) string {
	n := int(pr.Cantidad)
	sust, tam := "hamburguesas", map[string]string{"simple": "simples", "doble": "dobles"}[pr.Tamano]
	if n == 1 {
		sust, tam = "hamburguesa", pr.Tamano
	}
	t := fmt.Sprintf("Elegí %d %s %s", n, sust, tam)
	if pr.Tamano == "cliente" {
		t = fmt.Sprintf("Elegí %d %s, simples o dobles", n, sust)
		if n == 1 {
			t = "Elegí 1 hamburguesa, simple o doble"
		}
	}
	if nb := int(pr.CantidadBebidas); nb > 0 {
		if pr.Tamano == "cliente" {
			t += ","
		}
		t += " y " + promos.Bebidas(nb)
	}
	if pr.Tamano == "cliente" {
		t += ": el precio es el mismo."
	} else {
		t += "."
	}
	if n > 1 || pr.CantidadBebidas > 1 {
		t += " Podés repetir la misma."
	}
	return t
}
