package pedidos

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	sqlc "forestburger/db/sqlc"
	"forestburger/internal/basetest"
)

// contador cuenta las consultas que pasan por él.
type contador struct {
	db        *sql.DB
	consultas int
}

func (c *contador) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	c.consultas++
	return c.db.ExecContext(ctx, q, args...)
}
func (c *contador) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	c.consultas++
	return c.db.PrepareContext(ctx, q)
}
func (c *contador) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	c.consultas++
	return c.db.QueryContext(ctx, q, args...)
}
func (c *contador) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	c.consultas++
	return c.db.QueryRowContext(ctx, q, args...)
}

// El Cotizador de las pantallas del cliente tiene que dar exactamente lo mismo que
// CalcularPresupuesto (el que usa el panel), también con una promo con bebidas y con delivery.
func TestCotizador_IgualQueCalcularPresupuesto(t *testing.T) {
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	ctx := context.Background()
	q := sqlc.New(db)
	pr, err := q.CreatePromo(ctx, sqlc.CreatePromoParams{Nombre: "Combo", Precio: "18000", Cantidad: 1, Tamano: "cliente", Dias: []int32{0, 1, 2, 3, 4, 5, 6}, Activa: true, CantidadBebidas: 2})
	if err != nil {
		t.Fatal(err)
	}
	q.AddProductoAPromo(ctx, sqlc.AddProductoAPromoParams{PromoID: pr.ID, ProductoID: c.classic.ID})
	q.AddProductoAPromo(ctx, sqlc.AddProductoAPromoParams{PromoID: pr.ID, ProductoID: c.gaseosa.ID})

	n := pedidoFigma(c)
	n.Items = append(n.Items, NuevoItem{Tamano: TamanoSimple, Cantidad: 2, Promo: &NuevaPromo{PromoID: pr.ID,
		Elegidas: []Elegida{{ProductoID: c.classic.ID, Tamano: TamanoDoble, Extras: []int32{c.cheddar.ID}}},
		Bebidas:  []int32{c.gaseosa.ID, c.gaseosa.ID}}})
	quiero, err := CalcularPresupuesto(ctx, db, n)
	if err != nil {
		t.Fatal(err)
	}

	aj, err := q.GetAjustes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, conAjustes := range []bool{true, false} {
		var ajp *sqlc.Ajuste
		if conAjustes {
			ajp = &aj
		}
		cot := NuevoCotizador(db, ajp)
		if err := cot.Precargar(ctx, n.Items); err != nil {
			t.Fatal(err)
		}
		tengo, err := cot.Presupuesto(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(tengo, quiero) {
			t.Errorf("con ajustes %v:\ncotizador %+v\npresupuesto %+v", conAjustes, tengo, quiero)
		}
	}
}

// Lo que no se puede pedir da el mismo error que en CalcularPresupuesto (son los avisos del
// carrito: "Sacamos algo de tu pedido: …").
func TestCotizador_MismosErrores(t *testing.T) {
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	ctx := context.Background()
	q := sqlc.New(db)
	agotado, err := q.CreateProducto(ctx, sqlc.CreateProductoParams{Nombre: "Oklahoma", Categoria: "hamburguesa", Precio: "15000"})
	if err != nil {
		t.Fatal(err)
	}
	q.UpdateDisponibleProducto(ctx, sqlc.UpdateDisponibleProductoParams{ID: agotado.ID, Disponible: false})

	casos := map[string]NuevoItem{
		"agotado":       {ProductoID: agotado.ID, Tamano: TamanoSimple, Cantidad: 1},
		"borrado":       {ProductoID: 9999, Tamano: TamanoSimple, Cantidad: 1},
		"extra apagado": {ProductoID: c.classic.ID, Tamano: TamanoSimple, Cantidad: 1, Extras: []NuevoExtra{{ExtraID: c.panceta.ID, Cantidad: 1}}},
		"extra borrado": {ProductoID: c.classic.ID, Tamano: TamanoSimple, Cantidad: 1, Extras: []NuevoExtra{{ExtraID: 9999, Cantidad: 1}}},
		"sin doble":     {ProductoID: c.gaseosa.ID, Tamano: TamanoDoble, Cantidad: 1},
		"promo borrada": {Tamano: TamanoSimple, Cantidad: 1, Promo: &NuevaPromo{PromoID: 9999}},
	}
	for nombre, it := range casos {
		n := NuevoPedido{Items: []NuevoItem{it}}
		_, quiero := CalcularPresupuesto(ctx, db, n)
		if quiero == nil {
			t.Fatalf("%s: CalcularPresupuesto no dio error", nombre)
		}
		cot := NuevoCotizador(db, nil)
		if err := cot.Precargar(ctx, n.Items); err != nil {
			t.Fatal(err)
		}
		if _, tengo := cot.Presupuesto(ctx, n); tengo == nil || tengo.Error() != quiero.Error() {
			t.Errorf("%s: cotizador %v, presupuesto %v", nombre, tengo, quiero)
		}
	}
}

// Precargar trae los productos y los extras en una consulta cada uno; cotizar después, aunque sea
// renglón por renglón y muchas veces, no vuelve a la base.
func TestCotizador_LeeUnaSolaVez(t *testing.T) {
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	ctx := context.Background()
	aj, err := sqlc.New(db).GetAjustes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var items []NuevoItem
	for range 5 {
		items = append(items,
			NuevoItem{ProductoID: c.classic.ID, Tamano: TamanoDoble, Cantidad: 1, Extras: []NuevoExtra{{ExtraID: c.cheddar.ID, Cantidad: 1}}},
			NuevoItem{ProductoID: c.gaseosa.ID, Tamano: TamanoSimple, Cantidad: 2})
	}
	cuenta := &contador{db: db}
	cot := NuevoCotizador(cuenta, &aj)
	if err := cot.Precargar(ctx, items); err != nil {
		t.Fatal(err)
	}
	if cuenta.consultas != 2 {
		t.Errorf("Precargar hizo %d consultas; quiero 2 (productos y extras)", cuenta.consultas)
	}
	for _, it := range items {
		if _, err := cot.Presupuesto(ctx, NuevoPedido{Items: []NuevoItem{it}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cot.Presupuesto(ctx, NuevoPedido{Entrega: EntregaDelivery, Items: items}); err != nil {
		t.Fatal(err)
	}
	if err := cot.Precargar(ctx, items); err != nil { // ya está todo: no consulta
		t.Fatal(err)
	}
	if cuenta.consultas != 2 {
		t.Errorf("después de cotizar hay %d consultas; quiero las mismas 2", cuenta.consultas)
	}
	// Un producto que no existe queda anotado: preguntarlo de nuevo no consulta.
	cot.Precargar(ctx, []NuevoItem{{ProductoID: 9999}})
	antes := cuenta.consultas
	if _, err := cot.Producto(ctx, 9999); err != sql.ErrNoRows {
		t.Errorf("producto inexistente: %v", err)
	}
	if cuenta.consultas != antes {
		t.Error("un producto que no existe se volvió a consultar")
	}
}
