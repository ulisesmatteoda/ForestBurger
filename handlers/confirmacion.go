package handlers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"

	sqlc "forestburger/db/sqlc"
)

// La confirmación de un pedido de la web (POST /pedido) puede llegar dos veces: un doble clic, un
// reintento porque tardó la respuesta, o el mismo carrito abierto en dos pestañas. Para que entre
// una sola vez, "Revisá tu pedido" manda en el form:
//
//   - huella: un resumen (sha256) del carrito y de los datos revisados. Si al confirmar el carrito o
//     los datos ya no son esos (se cambiaron en otra pestaña), el form quedó viejo y vuelve a
//     revisión.
//   - clave: un código al azar que identifica este intento. Se guarda en la cookie fb_confirmacion
//     junto con la huella y se reusa mientras la huella sea la misma (recargar o abrir otra pestaña
//     da la misma clave); si el carrito o los datos cambian, se emite otra.
//
// El pedido guarda sha256(clave + huella) en pedido.clave, con un índice único: el mismo intento
// no puede entrar dos veces, y un reintento recibe el link del pedido que ya se guardó.

const cookieConfirmacion = "fb_confirmacion"

// intentoConfirmacion es lo que guarda la cookie fb_confirmacion.
type intentoConfirmacion struct {
	Huella string `json:"h"`
	Clave  string `json:"c"`
}

// huellaPedido resume el carrito y los datos revisados. Se calcula sobre el carrito ya depurado
// (el que queda en la cookie), así que da lo mismo al mostrar la revisión que al confirmar.
func huellaPedido(c carrito, d datosCliente) string {
	crudo, _ := json.Marshal(struct {
		Lineas []lineaCarrito `json:"l"`
		Datos  datosCliente   `json:"d"`
	}{c.Lineas, d})
	suma := sha256.Sum256(crudo)
	return hex.EncodeToString(suma[:])
}

// claveDeIntento devuelve la clave de este intento: la de la cookie si es del mismo carrito y los
// mismos datos (misma huella), o una nueva (que queda en la cookie).
func claveDeIntento(w http.ResponseWriter, r *http.Request, huella string) string {
	var actual intentoConfirmacion
	leerCookieJSON(r, cookieConfirmacion, &actual)
	if actual.Huella == huella && actual.Clave != "" {
		return actual.Clave
	}
	nueva := intentoConfirmacion{Huella: huella, Clave: claveAlAzar()}
	guardarCookieJSON(w, cookieConfirmacion, nueva)
	return nueva.Clave
}

func claveAlAzar() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// claveGuardada es lo que va a pedido.clave: el mismo código con otro carrito es otra clave.
func claveGuardada(clave, huella string) string {
	suma := sha256.Sum256([]byte(clave + ":" + huella))
	return hex.EncodeToString(suma[:])
}

// pedidoYaRecibido responde a un reintento: manda al seguimiento del pedido que ya se guardó. Solo
// borra el carrito (y la cookie del intento) si la cookie todavía es de ese mismo intento, o sea,
// si la respuesta del primer envío no llegó a borrarlo. Si el cliente ya empezó otro pedido, no se
// toca.
func pedidoYaRecibido(w http.ResponseWriter, r *http.Request, p sqlc.Pedido, clave, huella string) {
	var actual intentoConfirmacion
	leerCookieJSON(r, cookieConfirmacion, &actual)
	if actual.Clave == clave && actual.Huella == huella {
		borrarCookie(w, cookieCarrito)
		borrarCookie(w, cookieConfirmacion)
	}
	http.Redirect(w, r, "/pedido/"+p.Token, http.StatusSeeOther)
}
