package notification

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// NewHandler returns the notification service's HTTP face: a user reads their
// own message history. Everything else it does is driven by events.
func NewHTTPHandler(store *Store, verifier *caller.Verifier) http.Handler {
	h := &handler{store: store}
	mux := http.NewServeMux()
	if verifier != nil {
		mux.Handle("GET /notifications", verifier.Middleware(http.HandlerFunc(h.list)))
	}
	return mux
}

type handler struct {
	store *Store
}

type notificationBody struct {
	ID        string    `json:"id"`
	Channel   string    `json:"channel"`
	Template  string    `json:"template"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	id, _ := caller.From(r.Context())
	if id.Subject == "" {
		apperr.Write(w, r, apperr.New(apperr.Forbidden, "a user context is required"))
		return
	}
	rows, err := h.store.List(r.Context(), id.Subject, 50)
	if err != nil {
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	items := make([]notificationBody, 0, len(rows))
	for _, n := range rows {
		items = append(items, notificationBody{
			ID: n.ID, Channel: n.Channel, Template: n.Template,
			Status: n.Status, CreatedAt: n.CreatedAt,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
}
