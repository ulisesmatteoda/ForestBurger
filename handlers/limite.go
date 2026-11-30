package handlers

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// limitador cuenta eventos por clave (una IP, un mail) dentro de una ventana de tiempo: cuántos
// intentos de login fallidos, cuántos pedidos. Vive en memoria: alcanza porque hay una sola
// instancia de la app, y si se reinicia, los contadores arrancan de cero (no pasa nada).
type limitador struct {
	mu       sync.Mutex
	eventos  map[string][]time.Time
	ventana  time.Duration
	maximo   int
	limpieza time.Time        // la última vez que se borraron las claves viejas
	ahora    func() time.Time // time.Now; los tests lo cambian para "adelantar el reloj"
}

func nuevoLimitador(maximo int, ventana time.Duration) *limitador {
	return &limitador{eventos: map[string][]time.Time{}, ventana: ventana, maximo: maximo, ahora: time.Now}
}

// recientes deja solo los eventos de la clave que están dentro de la ventana. Con el mutex tomado.
func (l *limitador) recientes(clave string, ahora time.Time) []time.Time {
	var quedan []time.Time
	for _, t := range l.eventos[clave] {
		if ahora.Sub(t) < l.ventana {
			quedan = append(quedan, t)
		}
	}
	if len(quedan) == 0 {
		delete(l.eventos, clave)
	} else {
		l.eventos[clave] = quedan
	}
	return quedan
}

// bloqueado dice si la clave ya llegó al máximo dentro de la ventana.
func (l *limitador) bloqueado(clave string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recientes(clave, l.ahora())) >= l.maximo
}

// registrar anota un evento de la clave. De paso, como mucho una vez por minuto, borra las claves
// que ya no tienen eventos dentro de la ventana: así el map no crece para siempre con IPs que
// probaron una vez y no volvieron.
func (l *limitador) registrar(clave string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ahora := l.ahora()
	l.eventos[clave] = append(l.recientes(clave, ahora), ahora)
	if ahora.Sub(l.limpieza) > time.Minute {
		l.limpieza = ahora
		for c := range l.eventos {
			l.recientes(c, ahora)
		}
	}
}

// limpiar olvida la clave (un login bien resetea los fallos).
func (l *limitador) limpiar(clave string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.eventos, clave)
}

// claves dice cuántas claves hay guardadas (para los tests de la limpieza).
func (l *limitador) claves() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.eventos)
}

// ipCliente devuelve la IP de quien hace el pedido.
//
// En Railway la app no recibe la conexión del navegador sino la de su proxy, así que RemoteAddr es
// la IP del proxy (la misma para todos). El proxy avisa la IP real en X-Forwarded-For, y lo hace
// AGREGANDO al final la IP desde la que le llegó la conexión. Lo que haya antes en el header lo
// manda el cliente tal cual, y puede ser cualquier cosa: alguien que manda
// "X-Forwarded-For: 1.2.3.4" llega como "1.2.3.4, <su IP real>". Por eso se toma el ÚLTIMO valor,
// el que puso el proxy, y no el primero: el primero lo elige el cliente, y con eso podría cambiar
// de "IP" en cada intento y saltarse los límites.
//
// Si un día hubiera dos proxies adelante (por ejemplo, Cloudflare + Railway), el último sería el
// del primer proxy y habría que tomar el anteúltimo. Sin el header (en local, en los tests), se
// usa la IP de la conexión.
func ipCliente(r *http.Request) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		valores := strings.Split(xff[len(xff)-1], ",")
		if ip := strings.TrimSpace(valores[len(valores)-1]); ip != "" {
			return ip
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
