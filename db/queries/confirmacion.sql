-- Lecturas de la transacción que guarda un pedido de la web (pedidos.Crear). FOR SHARE bloquea las
-- filas hasta que termina: varios pedidos pueden leerlas a la vez, pero quien quiera cambiarlas o
-- borrarlas (el panel) espera al commit. Así el pedido se guarda con lo que leyó, o ve el cambio.
-- Se leen en el mismo orden en que el panel guarda Ajustes (ajustes, horarios), para no trabarse.
-- Las vistas (carrito, presupuesto) usan las lecturas comunes: navegar nunca espera al panel.

-- name: GetAjustesParaPedido :one
SELECT * FROM ajustes WHERE id = 1 FOR SHARE;

-- name: ListHorariosParaPedido :many
SELECT * FROM horario ORDER BY dia FOR SHARE;

-- name: GetProductoParaPedido :one
SELECT * FROM producto WHERE id = $1 FOR SHARE;

-- name: GetExtraParaPedido :one
SELECT * FROM extra WHERE id = $1 FOR SHARE;

-- name: GetPromoParaPedido :one
SELECT * FROM promo WHERE id = $1 FOR SHARE;
