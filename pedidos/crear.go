package pedidos

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	sqlc "forestburger/db/sqlc"

	"github.com/lib/pq"
)

// Valores que se guardan en la base (los CHECK de db/schema.sql aceptan solo estos).
const (
	OrigenWeb      = "web"
	OrigenWhatsapp = "whatsapp"
	OrigenTelefono = "telefono"
	OrigenLocal    = "local"

	EntregaRetiro   = "retiro"
	EntregaDelivery = "delivery"

	PagoEfectivo      = "efectivo"
	PagoTransferencia = "transferencia"

	EstadoPendiente  = "pendiente"
	EstadoConfirmado = "confirmado"
	EstadoEntregado  = "entregado"
	EstadoCancelado  = "cancelado"
	// EventoRecibido es el primer renglón del historial de todo pedido.
	EventoRecibido = "recibido"

	TamanoSimple = "simple"
	TamanoDoble  = "doble"
)

const (
	largoToken        = 12
	letrasToken       = "abcdefghijkmnpqrstuvwxyz23456789" // sin 0/o ni 1/l, que se confunden al dictarlo
	largoMaxCliente   = 100
	largoMaxDireccion = 200
	// LargoMaxAclaraciones es el tope de "sin cebolla, bien cocida…" de un ítem.
	LargoMaxAclaraciones = 200
)

// NuevoPedido es lo que hace falta para crear un pedido. No lleva precios: los pone Crear con los
// de la base.
type NuevoPedido struct {
	Cliente, Telefono string
	Origen            string
	Entrega           string
	Direccion         string
	Pago              string
	Notas             string
	DescuentoPct      int      // un porcentaje del subtotal...
	DescuentoFijo     Centavos // ...o un monto fijo (no los dos)
	DescuentoMotivo   string
	Items             []NuevoItem

	// Opcionales. Estado vacío es pendiente (lo que llega de la web); "Cargar pedido" lo crea
	// confirmado. CreadoEn vacío es ahora; el seed lo usa para armar pedidos de días anteriores.
	Estado    string
	DemoraMin int
	CreadoEn  time.Time

	// Para los pedidos de la web (los pone ConfirmarPedido):
	//   - Clave identifica el intento de confirmación (ver pedido.clave en db/schema.sql): con una
	//     clave que ya tiene pedido, Crear devuelve ese pedido y ErrPedidoRepetido.
	//   - TotalEsperado es el total que el cliente vio al confirmar: si los precios cambiaron y el
	//     total no coincide, no guarda nada y devuelve ErrTotalCambio.
	//   - ReglasWeb decide dentro de la transacción lo que depende del estado del local: abierto,
	//     delivery activo y pedido mínimo.
	Clave         string
	TotalEsperado *Centavos
	ReglasWeb     bool
}

// NuevoItem es un producto del pedido, con su tamaño, cuántos, los extras de cada unidad y lo que
// pide el cliente para ese ítem ("sin cebolla").
type NuevoItem struct {
	ProductoID   int32
	Tamano       string
	Cantidad     int
	Extras       []NuevoExtra
	Aclaraciones string
	// Promo: si viene, el ítem es una promo armada por el cliente (ProductoID y Extras no se usan;
	// Cantidad es cuántas promos iguales).
	Promo *NuevaPromo
}

// NuevaPromo es una promo con las hamburguesas y las bebidas que eligió el cliente ("Armá tu
// promo"). Bebidas son los ids de las bebidas elegidas (puede repetir).
type NuevaPromo struct {
	PromoID  int32
	Elegidas []Elegida
	Bebidas  []int32
}

// CategoriaBebida es la categoría de los productos que entran en el cupo de bebidas de una promo.
const CategoriaBebida = "bebida"

// Elegida es una hamburguesa de la promo: cuál, de qué tamaño y con qué extras (uno de cada uno).
type Elegida struct {
	ProductoID int32
	Tamano     string
	Extras     []int32
}

type NuevoExtra struct {
	ExtraID  int32
	Cantidad int
}

// ErrPedidoInvalido envuelve los errores de datos (para mostrarlos al usuario); los demás son de
// la base.
var ErrPedidoInvalido = errors.New("pedido inválido")

// ErrPedidoRepetido: ya hay un pedido con esa clave (un doble clic o un reintento). Crear lo
// devuelve junto con ese pedido, que es el que hay que mostrar.
var ErrPedidoRepetido = errors.New("ese pedido ya se había recibido")

// ErrTotalCambio: el total calculado con los precios de ahora no es el que vio el cliente. No se
// guardó nada: hay que mostrarle el total nuevo y que vuelva a confirmar.
var ErrTotalCambio = errors.New("el total cambió")

// restriccionClave es el índice único de pedido.clave (db/schema.sql).
const restriccionClave = "pedido_clave_unica"

func invalido(formato string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrPedidoInvalido, fmt.Sprintf(formato, args...))
}

// Crear valida el pedido, toma los precios de la base, hace las cuentas y lo guarda con sus ítems,
// sus extras y su historial, todo en una transacción. Adentro lee los ajustes, los horarios, los
// productos, los extras y las promos con FOR SHARE (db/queries/confirmacion.sql): si el panel
// cambia un precio, el stock o cierra el local mientras tanto, espera a que esto termine. Así el
// pedido se guarda con lo que leyó, o ve el cambio y avisa.
func Crear(ctx context.Context, db *sql.DB, n NuevoPedido) (sqlc.Pedido, error) {
	if err := validar(&n); err != nil {
		return sqlc.Pedido{}, err
	}
	if n.Clave != "" {
		if p, err := sqlc.New(db).GetPedidoPorClave(ctx, nullTexto(n.Clave)); err == nil {
			return p, ErrPedidoRepetido
		} else if !errors.Is(err, sql.ErrNoRows) {
			return sqlc.Pedido{}, err
		}
	}
	p, err := crearEnTransaccion(ctx, db, n)
	if n.Clave != "" && esClaveRepetida(err) {
		// Otro envío con la misma clave se guardó mientras tanto: el índice único hizo esperar a
		// este hasta que el otro terminó. Se devuelve ese pedido.
		previo, errPrevio := sqlc.New(db).GetPedidoPorClave(ctx, nullTexto(n.Clave))
		if errPrevio != nil {
			return sqlc.Pedido{}, errPrevio
		}
		return previo, ErrPedidoRepetido
	}
	return p, err
}

func crearEnTransaccion(ctx context.Context, db *sql.DB, n NuevoPedido) (sqlc.Pedido, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return sqlc.Pedido{}, err
	}
	defer tx.Rollback() // no hace nada si ya se hizo Commit
	q := sqlc.New(db).WithTx(tx)

	// Primero los ajustes y después los horarios: el mismo orden en que los guarda el panel.
	aj, err := q.GetAjustesParaPedido(ctx)
	if err != nil {
		return sqlc.Pedido{}, err
	}
	if n.ReglasWeb {
		if err := reglasDelLocal(ctx, q, aj, n); err != nil {
			return sqlc.Pedido{}, err
		}
	}
	items, c, err := cotizar(ctx, lectorBloqueante{q}, n, &aj)
	if err != nil {
		return sqlc.Pedido{}, err
	}
	if n.ReglasWeb && aj.PedidoMinimo.Valid {
		// Sobre el subtotal recién calculado (sin el envío), con los precios bloqueados.
		minimo, err := CentavosDe(aj.PedidoMinimo.String)
		if err != nil {
			return sqlc.Pedido{}, err
		}
		if c.Subtotal < minimo {
			return sqlc.Pedido{}, invalido("el pedido mínimo es de %s", minimo.Pesos())
		}
	}
	if n.TotalEsperado != nil && *n.TotalEsperado != c.Total {
		return sqlc.Pedido{}, ErrTotalCambio
	}

	token, err := nuevoToken()
	if err != nil {
		return sqlc.Pedido{}, err
	}
	demora := sql.NullInt16{}
	if n.DemoraMin > 0 {
		demora = sql.NullInt16{Int16: int16(n.DemoraMin), Valid: true}
	}
	p, err := q.CreatePedido(ctx, sqlc.CreatePedidoParams{
		CreadoEn:        n.CreadoEn,
		Cliente:         n.Cliente,
		Telefono:        n.Telefono,
		Origen:          n.Origen,
		Entrega:         n.Entrega,
		Direccion:       n.Direccion,
		Pago:            n.Pago,
		Notas:           n.Notas,
		Estado:          n.Estado,
		DemoraMin:       demora,
		Subtotal:        c.Subtotal.Texto(),
		DescuentoPct:    int16(n.DescuentoPct),
		DescuentoMotivo: n.DescuentoMotivo,
		Descuento:       c.Descuento.Texto(),
		CostoEnvio:      c.Envio.Texto(),
		Total:           c.Total.Texto(),
		Token:           token,
		Clave:           nullTexto(n.Clave),
	})
	if err != nil {
		return sqlc.Pedido{}, err
	}
	for _, it := range items {
		it.item.PedidoID = p.ID
		guardado, err := q.CreateItemPedido(ctx, it.item)
		if err != nil {
			return sqlc.Pedido{}, err
		}
		for _, e := range it.extras {
			e.ItemPedidoID = guardado.ID
			if err := q.CreateItemPedidoExtra(ctx, e); err != nil {
				return sqlc.Pedido{}, err
			}
		}
	}
	if err := guardarEventosIniciales(ctx, q, p); err != nil {
		return sqlc.Pedido{}, err
	}
	return p, tx.Commit()
}

// reglasDelLocal revisa, con los ajustes y los horarios bloqueados, lo que depende del estado del
// local: que esté abierto y, si es delivery, que se esté haciendo delivery.
func reglasDelLocal(ctx context.Context, q *sqlc.Queries, aj sqlc.Ajuste, n NuevoPedido) error {
	filas, err := q.ListHorariosParaPedido(ctx)
	if err != nil {
		return err
	}
	horarios := make([]Horario, len(filas))
	for i, h := range filas {
		horarios[i] = Horario{Dia: int(h.Dia), Abierto: h.Abierto, Desde: h.Desde, Hasta: h.Hasta}
	}
	if !AbiertoAhora(aj.LocalAbierto, horarios, time.Now()) {
		return invalido("ahora estamos cerrados: no podemos tomar el pedido")
	}
	if n.Entrega == EntregaDelivery && !aj.DeliveryActivo {
		return invalido("hoy no hacemos delivery: elegí retiro en el local")
	}
	return nil
}

// esClaveRepetida dice si el error es el del índice único de pedido.clave.
func esClaveRepetida(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == restriccionClave
}

func nullTexto(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// validar revisa lo que no depende de la base y completa los valores por defecto.
func validar(n *NuevoPedido) error {
	n.Cliente = strings.TrimSpace(n.Cliente)
	n.Direccion = strings.TrimSpace(n.Direccion)
	switch {
	case n.Cliente == "":
		return invalido("falta el nombre del cliente")
	case len([]rune(n.Cliente)) > largoMaxCliente:
		return invalido("el nombre del cliente es muy largo")
	case n.Origen != OrigenWeb && n.Origen != OrigenWhatsapp && n.Origen != OrigenTelefono && n.Origen != OrigenLocal:
		return invalido("origen inválido %q", n.Origen)
	case n.Entrega != EntregaRetiro && n.Entrega != EntregaDelivery:
		return invalido("entrega inválida %q", n.Entrega)
	case n.Entrega == EntregaDelivery && n.Direccion == "":
		return invalido("falta la dirección para el delivery")
	case len([]rune(n.Direccion)) > largoMaxDireccion:
		return invalido("la dirección es muy larga")
	case n.Pago != PagoEfectivo && n.Pago != PagoTransferencia:
		return invalido("forma de pago inválida %q", n.Pago)
	case n.DescuentoPct < 0 || n.DescuentoPct > 100:
		return invalido("el descuento tiene que ser de 0 a 100%%")
	case n.DescuentoFijo < 0:
		return invalido("el descuento no puede ser negativo")
	case n.DescuentoPct > 0 && n.DescuentoFijo > 0:
		return invalido("el descuento es en %% o en $, no los dos")
	case len(n.Items) == 0:
		return invalido("el pedido no tiene productos")
	case n.DemoraMin < 0:
		return invalido("demora inválida")
	}
	if n.Entrega == EntregaRetiro {
		n.Direccion = "" // un retiro no lleva dirección aunque haya quedado escrita
	}
	if n.Estado == "" {
		n.Estado = EstadoPendiente
	}
	if n.Estado != EstadoPendiente && n.Estado != EstadoConfirmado && n.Estado != EstadoEntregado && n.Estado != EstadoCancelado {
		return invalido("estado inválido %q", n.Estado)
	}
	if n.CreadoEn.IsZero() {
		n.CreadoEn = time.Now()
	}
	return validarItems(n.Items)
}

// validarItems revisa los renglones sin ir a la base (lo usan Crear y Presupuesto).
func validarItems(items []NuevoItem) error {
	for _, it := range items {
		if it.Cantidad < 1 {
			return invalido("las cantidades tienen que ser al menos 1")
		}
		if it.Tamano != TamanoSimple && it.Tamano != TamanoDoble {
			return invalido("tamaño inválido %q", it.Tamano)
		}
		if len([]rune(it.Aclaraciones)) > LargoMaxAclaraciones {
			return invalido("las aclaraciones son muy largas")
		}
		for _, e := range it.Extras {
			if e.Cantidad < 1 {
				return invalido("las cantidades de los extras tienen que ser al menos 1")
			}
		}
	}
	return nil
}

// lector es de dónde salen los productos, los extras y las promos al cotizar: lectorComun para el
// presupuesto y las vistas (no espera a nadie), lectorBloqueante dentro de la transacción de Crear.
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

// cotizar busca los precios en la base (productos, extras y el envío de Ajustes) y hace las
// cuentas. Es lo mismo para el presupuesto que se ve al armar el pedido y para el que se guarda.
// aj son los ajustes ya leídos (en Crear, bloqueados); con nil los lee si hace falta.
func cotizar(ctx context.Context, lec lector, n NuevoPedido, aj *sqlc.Ajuste) ([]itemArmado, Cuentas, error) {
	items, lineas, err := armarItems(ctx, lec, n.Items)
	if err != nil {
		return nil, Cuentas{}, err
	}
	envio := Centavos(0)
	if n.Entrega == EntregaDelivery {
		if aj == nil {
			comun, ok := lec.(lectorComun)
			if !ok {
				return nil, Cuentas{}, errors.New("cotizar: faltan los ajustes")
			}
			leidos, err := comun.q.GetAjustes(ctx)
			if err != nil {
				return nil, Cuentas{}, err
			}
			aj = &leidos
		}
		if envio, err = CentavosDe(aj.CostoEnvio); err != nil {
			return nil, Cuentas{}, err
		}
	}
	return items, Calcular(lineas, Descuento{Pct: n.DescuentoPct, Fijo: n.DescuentoFijo}, envio), nil
}

// itemArmado es un ítem listo para guardar, con la copia del nombre y del precio.
type itemArmado struct {
	item   sqlc.CreateItemPedidoParams
	extras []sqlc.CreateItemPedidoExtraParams
}

// armarItems busca cada producto y extra en la base y copia su nombre y su precio de ahora.
func armarItems(ctx context.Context, lec lector, nuevos []NuevoItem) ([]itemArmado, []Linea, error) {
	items := make([]itemArmado, 0, len(nuevos))
	lineas := make([]Linea, 0, len(nuevos))
	for _, n := range nuevos {
		if n.Promo != nil {
			it, linea, err := armarPromo(ctx, lec, n)
			if err != nil {
				return nil, nil, err
			}
			items = append(items, it)
			lineas = append(lineas, linea)
			continue
		}
		prod, err := lec.producto(ctx, n.ProductoID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, invalido("uno de los productos ya no está en el menú")
		}
		if err != nil {
			return nil, nil, err
		}
		if !prod.Disponible {
			return nil, nil, invalido("%s está agotado", prod.Nombre)
		}
		precioTexto := prod.Precio
		if n.Tamano == TamanoDoble {
			if !prod.PrecioDoble.Valid {
				return nil, nil, invalido("%s no tiene versión doble", prod.Nombre)
			}
			precioTexto = prod.PrecioDoble.String
		}
		precio, err := CentavosDe(precioTexto)
		if err != nil {
			return nil, nil, err
		}

		it := itemArmado{item: sqlc.CreateItemPedidoParams{
			ProductoID:     sql.NullInt32{Int32: prod.ID, Valid: true},
			Nombre:         prod.Nombre,
			Tamano:         n.Tamano,
			Cantidad:       int16(n.Cantidad),
			PrecioUnitario: precio.Texto(),
			Aclaraciones:   strings.TrimSpace(n.Aclaraciones),
		}}
		linea := Linea{Cantidad: n.Cantidad, Precio: precio}
		for _, ne := range n.Extras {
			ext, err := lec.extra(ctx, ne.ExtraID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil, invalido("uno de los extras ya no está disponible")
			}
			if err != nil {
				return nil, nil, err
			}
			if !ext.Disponible {
				return nil, nil, invalido("%s no está disponible", ext.Nombre)
			}
			precioExtra, err := CentavosDe(ext.Precio)
			if err != nil {
				return nil, nil, err
			}
			it.extras = append(it.extras, sqlc.CreateItemPedidoExtraParams{
				ExtraID:        sql.NullInt32{Int32: ext.ID, Valid: true},
				Nombre:         ext.Nombre,
				Cantidad:       int16(ne.Cantidad),
				PrecioUnitario: precioExtra.Texto(),
			})
			linea.Extras = append(linea.Extras, LineaExtra{Cantidad: ne.Cantidad, Precio: precioExtra})
		}
		items = append(items, it)
		lineas = append(lineas, linea)
	}
	return items, lineas, nil
}

// armarPromo valida la promo armada por el cliente y la cotiza: el precio fijo de la promo más los
// extras de cada hamburguesa. Tiene que estar activa y ser de hoy, con la cantidad justa de
// hamburguesas, todas de la promo, disponibles y del tamaño que dice la promo; y lo mismo con las
// bebidas, si la promo trae.
func armarPromo(ctx context.Context, lec lector, n NuevoItem) (itemArmado, Linea, error) {
	np := n.Promo
	pr, err := lec.promo(ctx, np.PromoID)
	if errors.Is(err, sql.ErrNoRows) {
		return itemArmado{}, Linea{}, invalido("esa promo ya no existe")
	}
	if err != nil {
		return itemArmado{}, Linea{}, err
	}
	hoy := int32(time.Now().In(Zona).Weekday())
	if !pr.Activa || !slices.Contains(pr.Dias, hoy) {
		return itemArmado{}, Linea{}, invalido("la promo %s no está disponible hoy", pr.Nombre)
	}
	if len(np.Elegidas) != int(pr.Cantidad) {
		return itemArmado{}, Linea{}, invalido("en la promo %s se eligen %d hamburguesas", pr.Nombre, pr.Cantidad)
	}
	if len(np.Bebidas) != int(pr.CantidadBebidas) {
		return itemArmado{}, Linea{}, invalido("en la promo %s se eligen %d bebidas", pr.Nombre, pr.CantidadBebidas)
	}
	entran, err := lec.productosDePromo(ctx, pr.ID)
	if err != nil {
		return itemArmado{}, Linea{}, err
	}
	precio, err := CentavosDe(pr.Precio)
	if err != nil {
		return itemArmado{}, Linea{}, err
	}
	it := itemArmado{item: sqlc.CreateItemPedidoParams{
		Nombre: pr.Nombre, Tamano: TamanoSimple, Cantidad: int16(n.Cantidad), PrecioUnitario: precio.Texto(),
		PromoID: sql.NullInt32{Int32: pr.ID, Valid: true},
	}}
	linea := Linea{Cantidad: n.Cantidad, Precio: precio}
	var partes []string
	for _, e := range np.Elegidas {
		if !slices.Contains(entran, e.ProductoID) {
			return itemArmado{}, Linea{}, invalido("esa hamburguesa no entra en la promo %s", pr.Nombre)
		}
		prod, err := lec.producto(ctx, e.ProductoID)
		if errors.Is(err, sql.ErrNoRows) {
			return itemArmado{}, Linea{}, invalido("uno de los productos de la promo ya no está en el menú")
		}
		if err != nil {
			return itemArmado{}, Linea{}, err
		}
		if prod.Categoria == CategoriaBebida {
			return itemArmado{}, Linea{}, invalido("%s va en las bebidas de la promo %s", prod.Nombre, pr.Nombre)
		}
		if !prod.Disponible {
			return itemArmado{}, Linea{}, invalido("%s está agotado", prod.Nombre)
		}
		tamano := e.Tamano
		if pr.Tamano != "cliente" {
			tamano = pr.Tamano // el de la promo, diga lo que diga el form
		}
		if tamano != TamanoSimple && tamano != TamanoDoble {
			return itemArmado{}, Linea{}, invalido("tamaño inválido %q", tamano)
		}
		if tamano == TamanoDoble && !prod.PrecioDoble.Valid {
			return itemArmado{}, Linea{}, invalido("%s no tiene versión doble", prod.Nombre)
		}
		parte := fmt.Sprintf("%s (%s)", prod.Nombre, tamano)
		for _, eid := range e.Extras {
			ext, err := lec.extra(ctx, eid)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && !ext.Disponible) {
				return itemArmado{}, Linea{}, invalido("ese extra no está disponible")
			}
			if err != nil {
				return itemArmado{}, Linea{}, err
			}
			pe, err := CentavosDe(ext.Precio)
			if err != nil {
				return itemArmado{}, Linea{}, err
			}
			it.extras = append(it.extras, sqlc.CreateItemPedidoExtraParams{
				ExtraID: sql.NullInt32{Int32: ext.ID, Valid: true}, Nombre: fmt.Sprintf("%s (%s)", ext.Nombre, prod.Nombre),
				Cantidad: 1, PrecioUnitario: pe.Texto(),
			})
			linea.Extras = append(linea.Extras, LineaExtra{Cantidad: 1, Precio: pe})
			parte += " + " + ext.Nombre
		}
		partes = append(partes, parte)
	}
	for _, id := range np.Bebidas {
		if !slices.Contains(entran, id) {
			return itemArmado{}, Linea{}, invalido("esa bebida no entra en la promo %s", pr.Nombre)
		}
		prod, err := lec.producto(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return itemArmado{}, Linea{}, invalido("una de las bebidas de la promo ya no está en el menú")
		}
		if err != nil {
			return itemArmado{}, Linea{}, err
		}
		if prod.Categoria != CategoriaBebida {
			return itemArmado{}, Linea{}, invalido("%s no es una bebida", prod.Nombre)
		}
		if !prod.Disponible {
			return itemArmado{}, Linea{}, invalido("%s está agotado", prod.Nombre)
		}
		partes = append(partes, prod.Nombre)
	}
	it.item.Detalle = strings.Join(partes, " · ")
	return it, linea, nil
}

// guardarEventosIniciales arma el historial con el que nace el pedido: siempre "recibido", y si ya
// entra confirmado (o más adelante, en el seed), los pasos hasta su estado.
func guardarEventosIniciales(ctx context.Context, q *sqlc.Queries, p sqlc.Pedido) error {
	momento := p.CreadoEn
	evento := func(estado, detalle string) error {
		err := q.CreateEventoPedido(ctx, sqlc.CreateEventoPedidoParams{PedidoID: p.ID, CreadoEn: momento, Estado: estado, Detalle: detalle})
		momento = momento.Add(2 * time.Minute)
		return err
	}
	if err := evento(EventoRecibido, ""); err != nil {
		return err
	}
	demora := ""
	if p.DemoraMin.Valid {
		demora = fmt.Sprintf("%d min", p.DemoraMin.Int16)
	}
	switch p.Estado {
	case EstadoConfirmado:
		return evento(EstadoConfirmado, demora)
	case EstadoEntregado:
		if err := evento(EstadoConfirmado, demora); err != nil {
			return err
		}
		momento = momento.Add(30 * time.Minute)
		return evento(EstadoEntregado, "")
	case EstadoCancelado:
		return evento(EstadoCancelado, "")
	}
	return nil
}

// nuevoToken arma el código del link de seguimiento (forestburger.com.ar/pedido/q9w1e5yh).
func nuevoToken() (string, error) {
	azar := make([]byte, largoToken)
	if _, err := rand.Read(azar); err != nil {
		return "", err
	}
	for i, b := range azar {
		azar[i] = letrasToken[int(b)%len(letrasToken)]
	}
	return string(azar), nil
}
