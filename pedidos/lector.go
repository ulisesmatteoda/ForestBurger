package pedidos

import (
	"context"
	"database/sql"
	"errors"

	sqlc "forestburger/db/sqlc"
)

// lector es de dónde salen los productos, los extras y las promos al cotizar:
//   - lectorComun: el presupuesto del panel (no espera a nadie);
//   - lectorMemo: las pantallas del cliente, que leen cada cosa una sola vez por solicitud;
//   - lectorBloqueante: dentro de la transacción de Crear.
type lector interface {
	producto(ctx context.Context, id int32) (sqlc.Producto, error)
	extra(ctx context.Context, id int32) (sqlc.Extra, error)
	promo(ctx context.Context, id int32) (sqlc.Promo, error)
	productosDePromo(ctx context.Context, id int32) ([]int32, error)
}

type lectorComun struct{ q *sqlc.Queries }

func (l lectorComun) producto(ctx context.Context, id int32) (sqlc.Producto, error) {
	return l.q.GetProducto(ctx, id)
}
func (l lectorComun) extra(ctx context.Context, id int32) (sqlc.Extra, error) {
	return l.q.GetExtra(ctx, id)
}
func (l lectorComun) promo(ctx context.Context, id int32) (sqlc.Promo, error) {
	return l.q.GetPromo(ctx, id)
}
func (l lectorComun) productosDePromo(ctx context.Context, id int32) ([]int32, error) {
	return l.q.ListProductosDePromo(ctx, id)
}
func (l lectorComun) ajustes(ctx context.Context) (sqlc.Ajuste, error) {
	return l.q.GetAjustes(ctx)
}

type lectorBloqueante struct{ q *sqlc.Queries }

func (l lectorBloqueante) producto(ctx context.Context, id int32) (sqlc.Producto, error) {
	return l.q.GetProductoParaPedido(ctx, id)
}
func (l lectorBloqueante) extra(ctx context.Context, id int32) (sqlc.Extra, error) {
	return l.q.GetExtraParaPedido(ctx, id)
}
func (l lectorBloqueante) promo(ctx context.Context, id int32) (sqlc.Promo, error) {
	return l.q.GetPromoParaPedido(ctx, id)
}
func (l lectorBloqueante) productosDePromo(ctx context.Context, id int32) ([]int32, error) {
	return l.q.ListProductosDePromo(ctx, id)
}

// lectorMemo recuerda lo que ya leyó: cada producto, extra o promo se busca en la base una sola
// vez por solicitud, aunque se cotice muchas veces (el carrito cotiza cada renglón para ver si
// sigue valiendo y después el total). Un nil guardado es "no existe": da sql.ErrNoRows sin volver
// a preguntar.
type lectorMemo struct {
	q         *sqlc.Queries
	productos map[int32]*sqlc.Producto
	extras    map[int32]*sqlc.Extra
	promos    map[int32]*sqlc.Promo
	dePromo   map[int32][]int32
}

func (l *lectorMemo) producto(ctx context.Context, id int32) (sqlc.Producto, error) {
	return recordar(ctx, l.productos, id, l.q.GetProducto)
}
func (l *lectorMemo) extra(ctx context.Context, id int32) (sqlc.Extra, error) {
	return recordar(ctx, l.extras, id, l.q.GetExtra)
}
func (l *lectorMemo) promo(ctx context.Context, id int32) (sqlc.Promo, error) {
	return recordar(ctx, l.promos, id, l.q.GetPromo)
}
func (l *lectorMemo) productosDePromo(ctx context.Context, id int32) ([]int32, error) {
	if ids, ok := l.dePromo[id]; ok {
		return ids, nil
	}
	ids, err := l.q.ListProductosDePromo(ctx, id)
	if err == nil {
		l.dePromo[id] = ids
	}
	return ids, err
}
func (l *lectorMemo) ajustes(ctx context.Context) (sqlc.Ajuste, error) {
	return l.q.GetAjustes(ctx)
}

// recordar busca id en memo y, si no está, lo lee con leer y lo guarda (también que no existe).
func recordar[T any](ctx context.Context, memo map[int32]*T, id int32, leer func(context.Context, int32) (T, error)) (T, error) {
	if v, ok := memo[id]; ok {
		if v == nil {
			var cero T
			return cero, sql.ErrNoRows
		}
		return *v, nil
	}
	v, err := leer(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		memo[id] = nil
		return v, err
	}
	if err != nil {
		return v, err
	}
	memo[id] = &v
	return v, nil
}

// Cotizador hace las cuentas de las pantallas del cliente (menú, burger, carrito) leyendo solo lo
// que hace falta y una sola vez: Precargar trae de un saque los productos y los extras de los
// renglones, y las promos se leen solo si algún renglón es una promo. Confirmar el pedido no lo
// usa: Crear vuelve a leer todo dentro de su transacción.
type Cotizador struct {
	lec *lectorMemo
	aj  *sqlc.Ajuste
}

// NuevoCotizador arma un cotizador para una solicitud. aj son los ajustes ya leídos (para el
// envío); con nil los lee si hace falta.
func NuevoCotizador(db sqlc.DBTX, aj *sqlc.Ajuste) *Cotizador {
	return &Cotizador{aj: aj, lec: &lectorMemo{
		q:         sqlc.New(db),
		productos: map[int32]*sqlc.Producto{},
		extras:    map[int32]*sqlc.Extra{},
		promos:    map[int32]*sqlc.Promo{},
		dePromo:   map[int32][]int32{},
	}}
}

// Precargar trae en una consulta los productos y en otra los extras de estos renglones (también
// los elegidos dentro de las promos) que todavía no se conocen. Lo que no está en la base queda
// anotado como que no existe.
func (c *Cotizador) Precargar(ctx context.Context, items []NuevoItem) error {
	var productos, extras []int32
	sumar := func(lista *[]int32, conocidos func(int32) bool, id int32) {
		if !conocidos(id) {
			*lista = append(*lista, id)
		}
	}
	conProducto := func(id int32) bool { _, ok := c.lec.productos[id]; return ok }
	conExtra := func(id int32) bool { _, ok := c.lec.extras[id]; return ok }
	for _, it := range items {
		if it.Promo == nil {
			sumar(&productos, conProducto, it.ProductoID)
			for _, e := range it.Extras {
				sumar(&extras, conExtra, e.ExtraID)
			}
			continue
		}
		for _, e := range it.Promo.Elegidas {
			sumar(&productos, conProducto, e.ProductoID)
			for _, id := range e.Extras {
				sumar(&extras, conExtra, id)
			}
		}
		for _, id := range it.Promo.Bebidas {
			sumar(&productos, conProducto, id)
		}
	}
	if len(productos) > 0 {
		filas, err := c.lec.q.ListProductosPorIDs(ctx, productos)
		if err != nil {
			return err
		}
		for _, id := range productos {
			c.lec.productos[id] = nil
		}
		c.PrecargarProductos(filas)
	}
	if len(extras) > 0 {
		filas, err := c.lec.q.ListExtrasPorIDs(ctx, extras)
		if err != nil {
			return err
		}
		for _, id := range extras {
			c.lec.extras[id] = nil
		}
		c.PrecargarExtras(filas)
	}
	return nil
}

// PrecargarProductos anota productos que la pantalla ya leyó (el menú lee todos).
func (c *Cotizador) PrecargarProductos(ps []sqlc.Producto) {
	for i := range ps {
		c.lec.productos[ps[i].ID] = &ps[i]
	}
}

// PrecargarExtras anota extras que la pantalla ya leyó (la burger lee todos para mostrarlos).
func (c *Cotizador) PrecargarExtras(es []sqlc.Extra) {
	for i := range es {
		c.lec.extras[es[i].ID] = &es[i]
	}
}

// Producto es el producto id (de la memoria si ya se leyó). sql.ErrNoRows si no existe.
func (c *Cotizador) Producto(ctx context.Context, id int32) (sqlc.Producto, error) {
	return c.lec.producto(ctx, id)
}

// Presupuesto es CalcularPresupuesto con lo que ya está en memoria.
func (c *Cotizador) Presupuesto(ctx context.Context, n NuevoPedido) (Presupuesto, error) {
	if err := validarItems(n.Items); err != nil {
		return Presupuesto{}, err
	}
	items, cuentas, err := cotizar(ctx, c.lec, n, c.aj)
	if err != nil {
		return Presupuesto{}, err
	}
	return presupuestoDe(items, cuentas), nil
}
