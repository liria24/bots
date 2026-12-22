package discordx

import (
	"strings"

	"github.com/disgoorg/disgo/events"
)

// ComponentRouteMeta describes routing metadata visible to component middleware.
type ComponentRouteMeta struct {
	Pattern    string
	Prefix     bool
	OpensModal bool
}

// ComponentHandler handles a matched component interaction.
type ComponentHandler func(e *events.ComponentInteractionCreate)

// ComponentMiddleware wraps a ComponentHandler and can inspect RouteMeta (e.g. OpensModal).
type ComponentMiddleware func(meta ComponentRouteMeta, next ComponentHandler) ComponentHandler

// ModalHandler handles a matched modal submit interaction.
type ModalHandler func(e *events.ModalSubmitInteractionCreate)

type componentRoute struct {
	meta    ComponentRouteMeta
	handler ComponentHandler
}

type modalRoute struct {
	pattern string
	prefix  bool
	handler ModalHandler
}

// ComponentRouter dispatches component and modal submit interactions by exact or prefix custom ID.
// Modal-opening routes set OpensModal: true so middleware never auto-defers them (Discord 3s Modal rule).
type ComponentRouter struct {
	componentMiddleware []ComponentMiddleware
	exactComponents     map[string]componentRoute
	prefixComponents    []componentRoute
	exactModals         map[string]modalRoute
	prefixModals        []modalRoute
}

// NewComponentRouter creates an empty ComponentRouter.
func NewComponentRouter(mw ...ComponentMiddleware) *ComponentRouter {
	return &ComponentRouter{
		componentMiddleware: mw,
		exactComponents:     make(map[string]componentRoute),
		exactModals:         make(map[string]modalRoute),
	}
}

// HandleComponent registers an exact custom ID component handler.
func (r *ComponentRouter) HandleComponent(customID string, handler ComponentHandler) {
	r.registerComponent(ComponentRouteMeta{Pattern: customID}, handler)
}

// HandleComponentModal registers an exact custom ID handler that responds with e.Modal(...).
func (r *ComponentRouter) HandleComponentModal(customID string, handler ComponentHandler) {
	r.registerComponent(ComponentRouteMeta{Pattern: customID, OpensModal: true}, handler)
}

// HandleComponentPrefix registers a prefix custom ID component handler.
func (r *ComponentRouter) HandleComponentPrefix(prefix string, handler ComponentHandler) {
	r.registerComponent(ComponentRouteMeta{Pattern: prefix, Prefix: true}, handler)
}

// HandleComponentPrefixModal registers a prefix custom ID handler that responds with e.Modal(...).
func (r *ComponentRouter) HandleComponentPrefixModal(prefix string, handler ComponentHandler) {
	r.registerComponent(ComponentRouteMeta{Pattern: prefix, Prefix: true, OpensModal: true}, handler)
}

func (r *ComponentRouter) registerComponent(meta ComponentRouteMeta, handler ComponentHandler) {
	wrapped := handler
	for i := len(r.componentMiddleware) - 1; i >= 0; i-- {
		wrapped = r.componentMiddleware[i](meta, wrapped)
	}
	route := componentRoute{meta: meta, handler: wrapped}
	if meta.Prefix {
		r.prefixComponents = append(r.prefixComponents, route)
		return
	}
	r.exactComponents[meta.Pattern] = route
}

// HandleModal registers an exact custom ID modal submit handler.
func (r *ComponentRouter) HandleModal(customID string, handler ModalHandler) {
	r.exactModals[customID] = modalRoute{pattern: customID, handler: handler}
}

// HandleModalPrefix registers a prefix custom ID modal submit handler.
func (r *ComponentRouter) HandleModalPrefix(prefix string, handler ModalHandler) {
	r.prefixModals = append(r.prefixModals, modalRoute{pattern: prefix, prefix: true, handler: handler})
}

// DispatchComponent dispatches e to the matching component route, returning true if handled.
func (r *ComponentRouter) DispatchComponent(customID string, e *events.ComponentInteractionCreate) bool {
	if route, ok := r.exactComponents[customID]; ok {
		route.handler(e)
		return true
	}
	for _, route := range r.prefixComponents {
		if strings.HasPrefix(customID, route.meta.Pattern) {
			route.handler(e)
			return true
		}
	}
	return false
}

// DispatchModal dispatches e to the matching modal submit route, returning true if handled.
func (r *ComponentRouter) DispatchModal(customID string, e *events.ModalSubmitInteractionCreate) bool {
	if route, ok := r.exactModals[customID]; ok {
		route.handler(e)
		return true
	}
	for _, route := range r.prefixModals {
		if strings.HasPrefix(customID, route.pattern) {
			route.handler(e)
			return true
		}
	}
	return false
}

// IsModalRoute reports whether customID matches a route marked OpensModal.
func (r *ComponentRouter) IsModalRoute(customID string) bool {
	if route, ok := r.exactComponents[customID]; ok {
		return route.meta.OpensModal
	}
	for _, route := range r.prefixComponents {
		if strings.HasPrefix(customID, route.meta.Pattern) {
			return route.meta.OpensModal
		}
	}
	return false
}
