package web

import (
	"fmt"
	"net/http"
	"sync"
)

// Gate fronts the /web routes so a browser subsystem that did not start cannot take Nas down: it
// answers every request with 503 web_unavailable, naming the cause, until Ready gives it the
// real handler.
type Gate struct {
	mu         sync.RWMutex
	h          http.Handler
	cause      error
	writeError func(http.ResponseWriter, *http.Request, int, string, string)
}

// NewGate returns a Gate that is unavailable until Ready or Fail is called.
func NewGate(writeError func(http.ResponseWriter, *http.Request, int, string, string)) *Gate {
	return &Gate{cause: fmt.Errorf("the browser is still starting"), writeError: writeError}
}

// Ready makes the gate serve h.
func (g *Gate) Ready(h http.Handler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.h, g.cause = h, nil
}

// Fail makes the gate answer 503 with cause.
func (g *Gate) Fail(cause error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.h, g.cause = nil, cause
}

// ServeHTTP implements http.Handler.
func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	h, cause := g.h, g.cause
	g.mu.RUnlock()
	if h == nil {
		g.writeError(w, r, http.StatusServiceUnavailable, CodeWebUnavailable, "the browser is unavailable: "+cause.Error())
		return
	}
	h.ServeHTTP(w, r)
}
