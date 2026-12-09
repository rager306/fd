package handlers

import (
	"context"
	"net/http"
	"time"

	"fd-api/embed"
	"fd-api/lifecycle"

	"github.com/gin-gonic/gin"
)

const (
	warmupStatusReady     = "ready"
	warmupStatusWarmingUp = "warming_up"
)

// WarmupHandler serves manual warmup status and trigger endpoints backed by a
// shared single-flight lifecycle.WarmupController.
type WarmupHandler struct {
	ctrl *lifecycle.WarmupController
}

// WarmupResponse is the wire shape returned by /warmup endpoints.
type WarmupResponse struct {
	Status   string  `json:"status"`
	Progress float64 `json:"progress"`
	Message  string  `json:"message,omitempty"`
}

// NewWarmupHandler wires lifecycle state and model warmup behavior using a
// dedicated WarmupController. Production callers sharing startup and recovery
// warmup should use NewWarmupHandlerWithController.
func NewWarmupHandler(state *lifecycle.State, model embed.Embedder, timeout time.Duration) *WarmupHandler {
	return NewWarmupHandlerWithController(lifecycle.NewWarmupController(context.Background(), state, model, timeout, nil))
}

// NewWarmupHandlerWithController creates a WarmupHandler backed by a shared
// single-flight WarmupController so GET /warmup reflects startup, recovery,
// and manual warmup activity and POST /warmup shares mutual exclusion and
// shutdown cancellation.
func NewWarmupHandlerWithController(ctrl *lifecycle.WarmupController) *WarmupHandler {
	return &WarmupHandler{ctrl: ctrl}
}

// Status returns current warmup readiness state.
func (h *WarmupHandler) Status(c *gin.Context) {
	c.JSON(http.StatusOK, h.response(""))
}

// Trigger starts background warmup when the model is not ready yet.
func (h *WarmupHandler) Trigger(c *gin.Context) {
	if h.ready() {
		c.JSON(http.StatusOK, h.response("already warm"))
		return
	}
	if h.ctrl != nil {
		h.ctrl.TriggerAsync()
	}
	c.JSON(http.StatusAccepted, h.response("warmup started"))
}

func (h *WarmupHandler) response(message string) WarmupResponse {
	status := warmupStatusWarmingUp
	progress := 0.0
	if h.ready() {
		status = warmupStatusReady
		progress = 1.0
	} else if h.ctrl != nil && h.ctrl.InProgress() {
		progress = 0.5
	}
	return WarmupResponse{Status: status, Progress: progress, Message: message}
}

func (h *WarmupHandler) ready() bool {
	if h.ctrl == nil {
		return false
	}
	state := h.ctrl.State()
	return state != nil && state.IsWarmupDone() && state.LastError() == nil
}
