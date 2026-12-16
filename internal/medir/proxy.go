// Package medir tiene un proxy TCP para medir, en los tests, cuánto cuesta cada pantalla contra
// una base que está lejos (como en staging). Se pone entre Go y Postgres, agrega un retardo a cada
// mensaje que va de la app a la base y cuenta esos mensajes: cada uno es una ida y vuelta.
// No cambia nada del código de la app, así que mide igual antes y después de un cambio.
package medir

import (
	"io"
	"net"
	"net/url"
	"sync/atomic"
	"time"
)

// Proxy reenvía a Postgres con un retardo por mensaje.
type Proxy struct {
	ln      net.Listener
	destino string
	retardo time.Duration
	idas    atomic.Int64
}

// NuevoProxy escucha en un puerto libre y reenvía al host de dsn. Devuelve el proxy y el dsn que
// hay que usar para pasar por él.
func NuevoProxy(dsn string, retardo time.Duration) (*Proxy, string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, "", err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	p := &Proxy{ln: ln, destino: u.Host, retardo: retardo}
	go p.aceptar()
	u.Host = ln.Addr().String()
	return p, u.String(), nil
}

// Idas es cuántos mensajes mandó la app a la base desde el último Reiniciar.
func (p *Proxy) Idas() int64 { return p.idas.Load() }

// Reiniciar pone la cuenta en cero.
func (p *Proxy) Reiniciar() { p.idas.Store(0) }

// Cerrar deja de aceptar conexiones.
func (p *Proxy) Cerrar() error { return p.ln.Close() }

func (p *Proxy) aceptar() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.atender(c)
	}
}

func (p *Proxy) atender(cliente net.Conn) {
	defer cliente.Close()
	base, err := net.Dial("tcp", p.destino)
	if err != nil {
		return
	}
	defer base.Close()
	go io.Copy(cliente, base) // la respuesta vuelve sin retardo: el retardo de ida ya simula la vuelta
	buf := make([]byte, 64<<10)
	for {
		n, err := cliente.Read(buf)
		if n > 0 {
			p.idas.Add(1)
			time.Sleep(p.retardo)
			if _, err := base.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
