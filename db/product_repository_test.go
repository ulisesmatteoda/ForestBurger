package db_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	sqlc "forestburger/db/sqlc"

	_ "github.com/lib/pq"
)

// setupTestDB inicializa la conexión y devuelve la instancia de Queries y una función de limpieza.
func setupTestDB(t *testing.T) (*sqlc.Queries, func()) {
	t.Helper()

	// La base de test (make test la recrea); nunca la de desarrollo, que tiene datos.
	connStr := os.Getenv("DATABASE_URL")
	if connStr == "" {
		connStr = "postgres://usuario:password@localhost:5432/forestburger_test?sslmode=disable"
	}
	conn, err := sql.Open("postgres", connStr)
	if err != nil {
		t.Fatalf("Error abriendo conexión: %v", err)
	}

	if err := conn.Ping(); err != nil {
		conn.Close()
		t.Fatalf("No se pudo conectar a la base de datos: %v", err)
	}

	cleanup := func() {
		conn.Close()
	}

	return sqlc.New(conn), cleanup
}

// probarCrearProducto inserta un producto y valida que no falle.
func probarCrearProducto(t *testing.T, queries *sqlc.Queries, ctx context.Context) sqlc.Producto {
	t.Helper()

	prod, err := queries.CreateProducto(ctx, sqlc.CreateProductoParams{
		Nombre:      "Hamburguesa Clásica",
		Categoria:   "hamburguesa",
		Precio:      "8500.00",
		Descripcion: sql.NullString{String: "Carne, queso y lechuga", Valid: true},
	})
	if err != nil {
		t.Fatalf("Error al crear producto: %v", err)
	}

	if prod.ID == 0 {
		t.Fatal("Se esperaba un ID autogenerado válido y se obtuvo 0")
	}

	return prod
}

// probarObtenerProducto consulta el producto por ID y valida sus campos.
func probarObtenerProducto(t *testing.T, queries *sqlc.Queries, ctx context.Context, id int32) sqlc.Producto {
	t.Helper()

	obtenido, err := queries.GetProducto(ctx, id)
	if err != nil {
		t.Fatalf("Error al obtener producto: %v", err)
	}

	if obtenido.Nombre != "Hamburguesa Clásica" {
		t.Errorf("Se esperaba 'Hamburguesa Clásica', se obtuvo '%s'", obtenido.Nombre)
	}

	return obtenido
}

// probarActualizarProducto modifica el producto y comprueba los cambios.
func probarActualizarProducto(t *testing.T, queries *sqlc.Queries, ctx context.Context, id int32) sqlc.Producto {
	t.Helper()

	actualizado, err := queries.UpdateProducto(ctx, sqlc.UpdateProductoParams{
		Version:     versionActual(t, queries, ctx, id),
		ID:          id,
		Nombre:      "Hamburguesa Doble Queso",
		Categoria:   "hamburguesa",
		Precio:      "9500.00",
		Descripcion: sql.NullString{String: "Doble cheddar y bacon", Valid: true},
	})
	if err != nil {
		t.Fatalf("Error al actualizar producto: %v", err)
	}

	if actualizado.Nombre != "Hamburguesa Doble Queso" {
		t.Errorf("Se esperaba 'Hamburguesa Doble Queso', se obtuvo '%s'", actualizado.Nombre)
	}

	return actualizado
}

// probarBorrarProducto elimina el producto por su ID.
func probarBorrarProducto(t *testing.T, queries *sqlc.Queries, ctx context.Context, id int32) {
	t.Helper()

	err := queries.DeleteProducto(ctx, id)
	if err != nil {
		t.Fatalf("Error al borrar producto: %v", err)
	}
}

// TestCRUDProducto orquesta el flujo completo de prueba invocando cada paso.
func TestCRUDProducto(t *testing.T) {
	queries, cleanup := setupTestDB(t)
	defer cleanup()

	ctx := context.Background()
	var prod sqlc.Producto

	t.Run("Crear Producto", func(t *testing.T) {
		prod = probarCrearProducto(t, queries, ctx)
	})

	t.Run("Obtener Producto", func(t *testing.T) {
		probarObtenerProducto(t, queries, ctx, prod.ID)
	})

	t.Run("Actualizar Producto", func(t *testing.T) {
		prod = probarActualizarProducto(t, queries, ctx, prod.ID)
	})

	t.Run("Borrar Producto", func(t *testing.T) {
		probarBorrarProducto(t, queries, ctx, prod.ID)
	})
}

// TestUpdateProducto verifica la query UpdateProducto: guarda todos los campos (incluido el
// precio doble), permite dejar el precio doble en NULL y avisa si el producto no existe.
func TestUpdateProducto(t *testing.T) {
	queries, cleanup := setupTestDB(t)
	defer cleanup()

	ctx := context.Background()
	prod := probarCrearProducto(t, queries, ctx)
	// Se registra después de cleanup() para que, al salir, corra antes de cerrar la conexión.
	defer func() { _ = queries.DeleteProducto(ctx, prod.ID) }()

	t.Run("Actualiza todos los campos incluido el precio doble", func(t *testing.T) {
		actualizado, err := queries.UpdateProducto(ctx, sqlc.UpdateProductoParams{
			Version:     versionActual(t, queries, ctx, prod.ID),
			ID:          prod.ID,
			Nombre:      "Hamburguesa Triple",
			Categoria:   "veggie",
			Precio:      "11000.00",
			PrecioDoble: sql.NullString{String: "13500.50", Valid: true},
			Descripcion: sql.NullString{String: "Triple carne", Valid: true},
		})
		if err != nil {
			t.Fatalf("Error al actualizar producto: %v", err)
		}

		obtenido, err := queries.GetProducto(ctx, prod.ID)
		if err != nil {
			t.Fatalf("Error al obtener producto: %v", err)
		}
		if obtenido != actualizado {
			t.Errorf("lo devuelto por UpdateProducto (%+v) no coincide con lo guardado (%+v)", actualizado, obtenido)
		}
		if obtenido.Nombre != "Hamburguesa Triple" || obtenido.Categoria != "veggie" || obtenido.Precio != "11000.00" {
			t.Errorf("campos incorrectos tras actualizar: %+v", obtenido)
		}
		if !obtenido.PrecioDoble.Valid || obtenido.PrecioDoble.String != "13500.50" {
			t.Errorf("precio doble = %+v, se esperaba 13500.50", obtenido.PrecioDoble)
		}
	})

	t.Run("Precio doble NULL lo borra", func(t *testing.T) {
		actualizado, err := queries.UpdateProducto(ctx, sqlc.UpdateProductoParams{
			Version:   versionActual(t, queries, ctx, prod.ID),
			ID:        prod.ID,
			Nombre:    "Hamburguesa Triple",
			Categoria: "veggie",
			Precio:    "11000.00",
		})
		if err != nil {
			t.Fatalf("Error al actualizar producto: %v", err)
		}
		if actualizado.PrecioDoble.Valid {
			t.Errorf("el precio doble debería ser NULL, es %+v", actualizado.PrecioDoble)
		}
		if actualizado.Descripcion.Valid {
			t.Errorf("la descripción debería ser NULL, es %+v", actualizado.Descripcion)
		}
	})

	t.Run("Con una versión vieja no guarda", func(t *testing.T) {
		vieja := versionActual(t, queries, ctx, prod.ID)
		if _, err := queries.UpdateProducto(ctx, sqlc.UpdateProductoParams{Version: vieja, ID: prod.ID, Nombre: "Primero", Categoria: "veggie", Precio: "12000.00"}); err != nil {
			t.Fatal(err)
		}
		_, err := queries.UpdateProducto(ctx, sqlc.UpdateProductoParams{Version: vieja, ID: prod.ID, Nombre: "Segundo", Categoria: "veggie", Precio: "11000.00"})
		if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("con la versión vieja se esperaba sql.ErrNoRows y se obtuvo %v", err)
		}
		if obtenido, _ := queries.GetProducto(ctx, prod.ID); obtenido.Nombre != "Primero" || obtenido.Precio != "12000.00" || obtenido.Version != vieja+1 {
			t.Errorf("el segundo guardado no tendría que pisar al primero: %+v", obtenido)
		}
	})

	t.Run("Producto inexistente devuelve sql.ErrNoRows", func(t *testing.T) {
		_, err := queries.UpdateProducto(ctx, sqlc.UpdateProductoParams{
			ID:        -1,
			Nombre:    "No existe",
			Categoria: "hamburguesa",
			Precio:    "1.00",
		})
		if !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("se esperaba sql.ErrNoRows y se obtuvo %v", err)
		}
	})
}

// versionActual es la versión guardada del producto: la que lleva un formulario recién abierto.
func versionActual(t *testing.T, queries *sqlc.Queries, ctx context.Context, id int32) int32 {
	t.Helper()
	p, err := queries.GetProducto(ctx, id)
	if err != nil {
		t.Fatalf("Error al obtener producto: %v", err)
	}
	return p.Version
}
