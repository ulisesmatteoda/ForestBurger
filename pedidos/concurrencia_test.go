package pedidos

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sqlc "forestburger/db/sqlc"
	"forestburger/internal/basetest"

	"github.com/lib/pq"
)

// Tests de lo que pasa cuando las cosas ocurren a la vez, con PostgreSQL de verdad: varios clientes
// pidiendo juntos, el mismo pedido que llega dos veces, y el panel cambiando precios, stock o el
// estado del local justo mientras se guarda un pedido.

// abrirLocal deja el local abierto todo el día (de 00:00 a 00:00 es "pasa la medianoche").
func abrirLocal(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`UPDATE horario SET abierto = true, desde = '00:00', hasta = '00:00'; UPDATE ajustes SET local_abierto = true`); err != nil {
		t.Fatal(err)
	}
}

// pedidoWeb es un pedido como lo manda la web: una Classic simple y una gaseosa, retiro.
func pedidoWeb(c catalogo, cliente string) NuevoPedido {
	return NuevoPedido{
		Cliente: cliente, Telefono: "2235551234", Origen: OrigenWeb, Entrega: EntregaRetiro, Pago: PagoEfectivo, ReglasWeb: true,
		Items: []NuevoItem{
			{ProductoID: c.classic.ID, Tamano: TamanoSimple, Cantidad: 1},
			{ProductoID: c.gaseosa.ID, Tamano: TamanoSimple, Cantidad: 1},
		},
	}
}

func centavos(c Centavos) *Centavos { return &c }

// crearALaVez larga los pedidos juntos (salen todos del mismo punto de partida) y devuelve lo que
// respondió Crear para cada uno, en el mismo orden.
func crearALaVez(ctx context.Context, db *sql.DB, nuevos []NuevoPedido) ([]sqlc.Pedido, []error) {
	pedidos := make([]sqlc.Pedido, len(nuevos))
	errs := make([]error, len(nuevos))
	largada := make(chan struct{})
	var wg sync.WaitGroup
	for i, n := range nuevos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-largada
			pedidos[i], errs[i] = Crear(ctx, db, n)
		}()
	}
	close(largada)
	wg.Wait()
	return pedidos, errs
}

// Dos y diez clientes distintos pidiendo a la vez: se guardan todos, cada uno completo (sus ítems,
// su total y su evento "recibido").
func TestCrear_ClientesALaVez(t *testing.T) {
	for _, cuantos := range []int{2, 10} {
		t.Run(fmt.Sprintf("%d clientes", cuantos), func(t *testing.T) {
			db := basetest.Abrir(t)
			c := cargarCatalogo(t, db)
			abrirLocal(t, db)
			ctx := context.Background()
			nuevos := make([]NuevoPedido, cuantos)
			for i := range nuevos {
				nuevos[i] = pedidoWeb(c, fmt.Sprintf("Cliente %d", i))
				nuevos[i].Clave = fmt.Sprintf("clave-%d", i)
			}
			guardados, errs := crearALaVez(ctx, db, nuevos)
			q := sqlc.New(db)
			ids := map[int32]bool{}
			for i, p := range guardados {
				if errs[i] != nil {
					t.Fatalf("cliente %d: %v", i, errs[i])
				}
				ids[p.ID] = true
				if p.Cliente != nuevos[i].Cliente || p.Total != "18000.00" {
					t.Errorf("cliente %d: %+v", i, p)
				}
				if items, _ := q.ListItemsPedido(ctx, p.ID); len(items) != 2 {
					t.Errorf("cliente %d: %d ítems, quiero 2", i, len(items))
				}
				if eventos, _ := q.ListEventosPedido(ctx, p.ID); len(eventos) != 1 || eventos[0].Estado != EventoRecibido {
					t.Errorf("cliente %d: historial %+v", i, eventos)
				}
			}
			if len(ids) != cuantos || contar(t, db, `SELECT count(*) FROM pedido`) != cuantos {
				t.Errorf("tendría que haber %d pedidos distintos", cuantos)
			}
		})
	}
}

// La misma confirmación que llega dos veces a la vez (doble clic, dos pestañas): entra una sola, y
// los dos envíos reciben el mismo pedido. Se repite unas vueltas para que los dos se crucen de
// verdad dentro de la transacción (el índice único hace esperar al segundo).
func TestCrear_MismaClaveALaVez(t *testing.T) {
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	abrirLocal(t, db)
	ctx := context.Background()
	for vuelta := range 5 {
		n := pedidoWeb(c, "Ulises")
		n.Clave = fmt.Sprintf("doble-%d", vuelta)
		guardados, errs := crearALaVez(ctx, db, []NuevoPedido{n, n})
		repetidos := 0
		for _, err := range errs {
			switch {
			case errors.Is(err, ErrPedidoRepetido):
				repetidos++
			case err != nil:
				t.Fatalf("vuelta %d: %v", vuelta, err)
			}
		}
		if repetidos != 1 || guardados[0].ID != guardados[1].ID || guardados[0].ID == 0 {
			t.Errorf("vuelta %d: quiero un pedido y un repetido con el mismo id: %v / %d, %d", vuelta, errs, guardados[0].ID, guardados[1].ID)
		}
		if n := contar(t, db, `SELECT count(*) FROM pedido WHERE clave = $1`, n.Clave); n != 1 {
			t.Errorf("vuelta %d: %d pedidos con la clave", vuelta, n)
		}
	}
	// Uno que llega después, con la misma clave, también recibe ese pedido (un reintento).
	n := pedidoWeb(c, "Ulises")
	n.Clave = "doble-0"
	if _, err := Crear(ctx, db, n); !errors.Is(err, ErrPedidoRepetido) {
		t.Errorf("reintento: %v", err)
	}
}

// Si el total cambió (un precio cambió mientras el cliente confirmaba), no se guarda nada.
func TestCrear_TotalEsperado(t *testing.T) {
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	abrirLocal(t, db)
	ctx := context.Background()
	n := pedidoWeb(c, "Ulises")
	n.TotalEsperado = centavos(16000 * 100) // vio $16.000; con los precios de ahora son $18.000
	if _, err := Crear(ctx, db, n); !errors.Is(err, ErrTotalCambio) {
		t.Fatalf("quiero ErrTotalCambio, vino %v", err)
	}
	if got := contar(t, db, `SELECT count(*) FROM pedido`); got != 0 {
		t.Errorf("no tendría que guardar nada: %d", got)
	}
	n.TotalEsperado = centavos(18000 * 100)
	if p, err := Crear(ctx, db, n); err != nil || p.Total != "18000.00" {
		t.Errorf("con el total bien: %+v %v", p, err)
	}
}

// El pedido mínimo se decide adentro, con el subtotal recién calculado (sin el envío).
func TestCrear_PedidoMinimoAdentro(t *testing.T) {
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	abrirLocal(t, db)
	if _, err := db.Exec(`UPDATE ajustes SET pedido_minimo = 20000`); err != nil {
		t.Fatal(err)
	}
	_, err := Crear(context.Background(), db, pedidoWeb(c, "Ulises")) // $18.000
	if !errors.Is(err, ErrPedidoInvalido) || !strings.Contains(err.Error(), "el pedido mínimo es de $20.000") {
		t.Errorf("quiero el aviso del mínimo, vino %v", err)
	}
	// El panel ("Cargar pedido") no tiene esas reglas.
	n := pedidoWeb(c, "Ulises")
	n.ReglasWeb = false
	if _, err := Crear(context.Background(), db, n); err != nil {
		t.Errorf("desde el panel: %v", err)
	}
}

// Un cambio del panel que ocurre justo mientras se guarda el pedido: el test lo deja a medio hacer
// (sin commit), Crear queda esperando por el bloqueo, y al commitear ve el cambio y avisa. Sin el
// bloqueo, Crear leería lo de antes y guardaría el pedido.
func TestCrear_CambiosDelPanelEnElMedio(t *testing.T) {
	casos := []struct {
		nombre, cambio, aviso string
	}{
		{"se agota", `UPDATE producto SET disponible = false WHERE nombre = 'Classic'`, "Classic está agotado"},
		{"se borra", `DELETE FROM producto WHERE nombre = 'Classic'`, "uno de los productos ya no está en el menú"},
		{"cierra el local", `UPDATE ajustes SET local_abierto = false`, "ahora estamos cerrados"},
		{"cambia el horario", `UPDATE horario SET abierto = false`, "ahora estamos cerrados"},
	}
	for _, caso := range casos {
		t.Run(caso.nombre, func(t *testing.T) {
			db := basetest.Abrir(t)
			c := cargarCatalogo(t, db)
			abrirLocal(t, db)
			ctx := context.Background()
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(caso.cambio); err != nil {
				t.Fatal(err)
			}
			listo := make(chan error, 1)
			go func() {
				_, err := Crear(ctx, db, pedidoWeb(c, "Ulises"))
				listo <- err
			}()
			select {
			case err := <-listo:
				t.Fatalf("Crear no esperó al cambio del panel: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			err = <-listo
			if !errors.Is(err, ErrPedidoInvalido) || !strings.Contains(err.Error(), caso.aviso) {
				t.Errorf("quiero el aviso %q, vino %v", caso.aviso, err)
			}
			if got := contar(t, db, `SELECT count(*) FROM pedido`); got != 0 {
				t.Errorf("no tendría que guardar el pedido: %d", got)
			}
		})
	}
}

// Carga: 20 confirmaciones a la vez mientras el panel cambia el precio y el stock de los mismos
// productos. Cada pedido tiene que terminar guardado o con un aviso claro: ni duplicados, ni
// errores inesperados, ni deadlocks, ni esperas que pasen el límite del contexto. No hay un máximo
// de tiempo fijo: eso se mide aparte (TestCrear_MedirConfirmacion).
func TestCrear_CargaConElPanelEditando(t *testing.T) {
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	abrirLocal(t, db)
	ctx, cancelar := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelar()
	resultado := cargaConPanel(t, ctx, db, c, 20)
	if resultado.guardados == 0 {
		t.Error("no se guardó ningún pedido")
	}
	t.Logf("%d guardados, %d con aviso; máximo %v", resultado.guardados, resultado.avisos, resultado.maximo)
}

// TestCrear_MedirConfirmacion mide cuánto tarda Crear con el panel editando. No corre en make test:
// MEDIR_CONFIRMACION=1 go test ./pedidos -run MedirConfirmacion -v, en un entorno parecido al de
// producción.
func TestCrear_MedirConfirmacion(t *testing.T) {
	if os.Getenv("MEDIR_CONFIRMACION") != "1" {
		t.Skip("medición opcional: MEDIR_CONFIRMACION=1")
	}
	db := basetest.Abrir(t)
	c := cargarCatalogo(t, db)
	abrirLocal(t, db)
	ctx, cancelar := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelar()
	r := cargaConPanel(t, ctx, db, c, 200)
	slices.Sort(r.duraciones)
	var suma time.Duration
	for _, d := range r.duraciones {
		suma += d
	}
	p95 := r.duraciones[len(r.duraciones)*95/100]
	t.Logf("%d confirmaciones: promedio %v, p95 %v, máximo %v (%d guardadas, %d con aviso)",
		len(r.duraciones), suma/time.Duration(len(r.duraciones)), p95, r.maximo, r.guardados, r.avisos)
}

type resultadoCarga struct {
	guardados, avisos int
	duraciones        []time.Duration
	maximo            time.Duration
}

// cargaConPanel larga cuantos pedidos a la vez (cada uno con su clave y el total que "vio": la
// Classic a $14.500 o a $15.000) y, en paralelo, el panel va alternando ese precio y de vez en
// cuando agota y repone la gaseosa, con pausas cortas como haría una persona apurada.
func cargaConPanel(t *testing.T, ctx context.Context, db *sql.DB, c catalogo, cuantos int) resultadoCarga {
	t.Helper()
	q := sqlc.New(db)
	panelListo := make(chan struct{})
	var errPanel error
	go func() {
		defer close(panelListo)
		for i := 0; ctx.Err() == nil && i < cuantos/2; i++ {
			time.Sleep(time.Millisecond)
			precio := []string{"14500", "15000"}[i%2]
			if _, err := q.UpdateProductoAPI(ctx, sqlc.UpdateProductoAPIParams{ID: c.classic.ID, Nombre: "Classic", Categoria: "hamburguesa", Precio: precio,
				PrecioDoble: sql.NullString{String: "16500", Valid: true}}); err != nil {
				errPanel = err
				return
			}
			if _, err := q.UpdateDisponibleProducto(ctx, sqlc.UpdateDisponibleProductoParams{ID: c.gaseosa.ID, Disponible: i%5 != 4}); err != nil {
				errPanel = err
				return
			}
		}
		q.UpdateDisponibleProducto(ctx, sqlc.UpdateDisponibleProductoParams{ID: c.gaseosa.ID, Disponible: true})
	}()

	r := resultadoCarga{duraciones: make([]time.Duration, cuantos)}
	errs := make([]error, cuantos)
	largada := make(chan struct{})
	var wg sync.WaitGroup
	for i := range cuantos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := pedidoWeb(c, fmt.Sprintf("Cliente %d", i))
			n.Clave = fmt.Sprintf("carga-%d", i)
			n.TotalEsperado = centavos([]Centavos{18000 * 100, 18500 * 100}[i%2])
			<-largada
			inicio := time.Now()
			_, errs[i] = Crear(ctx, db, n)
			r.duraciones[i] = time.Since(inicio)
		}()
	}
	close(largada)
	wg.Wait()
	<-panelListo

	if errPanel != nil {
		t.Errorf("el panel no pudo guardar: %v", errPanel)
	}
	for i, err := range errs {
		r.maximo = max(r.maximo, r.duraciones[i])
		var pqErr *pq.Error
		switch {
		case err == nil:
			r.guardados++
		case errors.Is(err, ErrTotalCambio), errors.Is(err, ErrPedidoInvalido):
			r.avisos++
		case errors.As(err, &pqErr) && pqErr.Code == "40P01":
			t.Errorf("pedido %d: deadlock: %v", i, err)
		case errors.Is(err, context.DeadlineExceeded):
			t.Errorf("pedido %d: pasó el límite de tiempo esperando un bloqueo", i)
		default:
			t.Errorf("pedido %d: error inesperado: %v", i, err)
		}
	}
	if got := contar(t, db, `SELECT count(*) FROM pedido`); got != r.guardados {
		t.Errorf("hay %d pedidos y se guardaron %d: alguno se duplicó o se perdió", got, r.guardados)
	}
	if got := contar(t, db, `SELECT count(*) FROM (SELECT clave FROM pedido GROUP BY clave HAVING count(*) > 1) d`); got != 0 {
		t.Errorf("%d claves repetidas", got)
	}
	// Cada pedido guardado tiene el total con el que se guardaron sus ítems.
	if got := contar(t, db, `SELECT count(*) FROM pedido p WHERE p.subtotal <>
		(SELECT sum(i.cantidad * i.precio_unitario) FROM item_pedido i WHERE i.pedido_id = p.id)`); got != 0 {
		t.Errorf("%d pedidos con el subtotal distinto de sus ítems", got)
	}
	return r
}

func contar(t *testing.T, db *sql.DB, consulta string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(consulta, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
