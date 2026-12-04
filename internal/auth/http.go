package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/donaina/echo/internal/platform/caller"
	apperr "github.com/donaina/echo/internal/platform/errors"
)

// CookieName is the refresh cookie. It is HttpOnly and SameSite=Strict: a
// browser never sees the token in JavaScript, and another site cannot send it.
const CookieName = "echo_refresh"

// NewHandler returns the auth service's HTTP face.
func NewHandler(svc *Service, verifier *caller.Verifier) http.Handler {
	h := &handler{svc: svc}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/register", h.register)
	mux.HandleFunc("POST /auth/login", h.login)
	mux.HandleFunc("POST /auth/refresh", h.refresh)
	mux.HandleFunc("POST /auth/logout", h.logout)
	mux.HandleFunc("GET /auth/.well-known/jwks.json", h.jwks)
	mux.HandleFunc("POST /auth/introspect", h.introspect)
	// Service-to-service only: another service asking who a user is owns no
	// copy of the user, and this is how it reads one (Article IX).
	if verifier != nil {
		mux.Handle("GET /auth/users/{id}", verifier.Middleware(http.HandlerFunc(h.user)))
	}
	return mux
}

type handler struct {
	svc *Service
}

type credentialsRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type tokenRequest struct {
	Token string `json:"token"`
}

type userBody struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

type sessionBody struct {
	AccessToken  string   `json:"access_token"`
	TokenType    string   `json:"token_type"`
	ExpiresIn    int64    `json:"expires_in"`
	RefreshToken string   `json:"refresh_token,omitempty"`
	User         userBody `json:"user"`
}

func (h *handler) register(w http.ResponseWriter, r *http.Request) {
	req, err := decode[credentialsRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	user, err := h.svc.Register(r.Context(), req.Email, req.Password)
	if err != nil {
		if errors.Is(err, ErrEmailTaken) {
			apperr.Write(w, r, apperr.New(apperr.Conflict, "that email is already registered"))
			return
		}
		apperr.Write(w, r, apperr.New(apperr.ValidationFailed, err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"user": userBody{ID: user.ID, Email: user.Email, Role: string(user.Role)},
	})
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	req, err := decode[credentialsRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	session, err := h.svc.Login(r.Context(), req.Email, req.Password,
		r.UserAgent(), HashIP(clientIP(r)))
	if err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			apperr.Write(w, r, apperr.New(apperr.Unauthenticated, "invalid email or password"))
			return
		}
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	h.writeSession(w, r, session)
}

func (h *handler) refresh(w http.ResponseWriter, r *http.Request) {
	presented := ""
	if c, err := r.Cookie(CookieName); err == nil {
		presented = c.Value
	}
	if presented == "" {
		body, err := decode[refreshRequest](w, r)
		if err == nil {
			presented = body.RefreshToken
		}
	}
	if presented == "" {
		apperr.Write(w, r, apperr.New(apperr.Unauthenticated, "a refresh token is required"))
		return
	}
	session, err := h.svc.Refresh(r.Context(), presented, r.UserAgent(), HashIP(clientIP(r)))
	if err != nil {
		if errors.Is(err, ErrInvalidCredentials) {
			clearCookie(w)
			apperr.Write(w, r, apperr.New(apperr.Unauthenticated, "the refresh token is not valid"))
			return
		}
		apperr.Write(w, r, apperr.Wrap(apperr.InternalError, err, "internal error"))
		return
	}
	h.writeSession(w, r, session)
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	token := bearer(r)
	if token != "" {
		if err := h.svc.Logout(r.Context(), token); err != nil {
			apperr.Write(w, r, err)
			return
		}
	}
	clearCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) user(w http.ResponseWriter, r *http.Request) {
	user, err := h.svc.User(r.Context(), r.PathValue("id"))
	if err != nil {
		apperr.Write(w, r, apperr.New(apperr.AccountNotFound, "no such user"))
		return
	}
	writeJSON(w, http.StatusOK, userBody{ID: user.ID, Email: user.Email, Role: string(user.Role)})
}

func (h *handler) jwks(w http.ResponseWriter, _ *http.Request) {
	set, err := h.svc.keys.JWKS()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(set)
}

func (h *handler) introspect(w http.ResponseWriter, r *http.Request) {
	req, err := decode[tokenRequest](w, r)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	result, err := h.svc.Introspect(r.Context(), req.Token)
	if err != nil {
		apperr.Write(w, r, err)
		return
	}
	out := map[string]any{"active": result.Active}
	if result.Active {
		out["sub"] = result.Subject
		out["sid"] = result.SessionID
		out["scope"] = result.Scope
		out["exp"] = result.ExpiresAt.Unix()
	}
	writeJSON(w, http.StatusOK, out)
}

// writeSession returns the access token in the body, and the refresh token in
// an HttpOnly cookie. A non-browser client — anything that does not ask for
// HTML — also gets the refresh token in the body, because it has no cookie
// jar to keep it in.
func (h *handler) writeSession(w http.ResponseWriter, r *http.Request, s Session) {
	body := sessionBody{
		AccessToken: s.AccessToken,
		TokenType:   "Bearer",
		ExpiresIn:   int64(s.ExpiresIn.Seconds()),
		User:        userBody{ID: s.User.ID, Email: s.User.Email, Role: string(s.User.Role)},
	}
	if !wantsHTML(r) {
		body.RefreshToken = s.Refresh
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    s.Refresh,
		Path:     "/v1/auth",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
		Expires:  time.Now().Add(h.svc.RefreshTTL),
		MaxAge:   int(h.svc.RefreshTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, body)
}

// HashIP stores a truncated hash of the client address, never the address.
func HashIP(ip string) string {
	if ip == "" {
		return ""
	}
	sum := sha256Hex(ip)
	return sum[:16]
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func wantsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/v1/auth",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func decode[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var v T
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, apperr.New(apperr.ValidationFailed,
			"the request body is not valid JSON for this endpoint")
	}
	return v, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
