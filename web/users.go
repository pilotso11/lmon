package web

import (
	"encoding/json"
	"errors"
	"net/http"

	"lmon/auth"
)

// SetAuth turns on logins: from then on every request goes through
// auth.Middleware. The store is read per request, so the call is safe at any
// time, but call it before Start so no request is served without it.
func (s *Server) SetAuth(store *auth.Store) {
	s.auth.Store(&authState{store: store, handler: auth.Middleware(store)(s.router)})
}

// authState keeps the store and the handler built from it together, so a
// request never sees one without the other.
type authState struct {
	store   *auth.Store
	handler http.Handler
}

func (s *Server) authStore() *auth.Store {
	if st := s.auth.Load(); st != nil {
		return st.store
	}
	return nil
}

func (s *Server) serveWithAuth(w http.ResponseWriter, r *http.Request) {
	setFrameHeaders(w)
	if st := s.auth.Load(); st != nil {
		st.handler.ServeHTTP(w, r)
		return
	}
	s.router.ServeHTTP(w, r)
}

// pageAuthData is merged into every page's template data.
func (s *Server) pageAuthData(r *http.Request) map[string]any {
	data := map[string]any{"AuthEnabled": false, "User": (*auth.User)(nil), "IsAdmin": true, "AdminEmail": "", "UsersError": "", "UsersLoaded": true}
	store := s.authStore()
	if store == nil {
		return data
	}
	data["AuthEnabled"] = true
	data["IsAdmin"] = false
	data["AdminEmail"] = store.AdminEmail()
	loaded, err := store.LoadState()
	data["UsersLoaded"] = loaded
	if err != nil {
		data["UsersError"] = err.Error()
	}
	if u, ok := auth.UserFromContext(r.Context()); ok {
		data["User"] = &u
		data["IsAdmin"] = u.Role == auth.RoleAdmin
	}
	return data
}

type userBody struct {
	Role auth.Role `json:"role"`
}

func writeUserError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, auth.ErrInvalidEmail), errors.Is(err, auth.ErrInvalidRole):
		code = http.StatusBadRequest
	case errors.Is(err, auth.ErrProtected):
		code = http.StatusForbidden
	case errors.Is(err, auth.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, auth.ErrExists), errors.Is(err, auth.ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, auth.ErrNotLoaded):
		code = http.StatusServiceUnavailable
	}
	auth.WriteJSONError(w, code, err.Error())
}

// usersStore returns the store, or writes 404 when logins are off.
func (s *Server) usersStore(w http.ResponseWriter) *auth.Store {
	store := s.authStore()
	if store == nil {
		auth.WriteJSONError(w, http.StatusNotFound, "logins are off")
	}
	return store
}

func readUserBody(w http.ResponseWriter, r *http.Request) (auth.Role, bool) {
	var body userBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		auth.WriteJSONError(w, http.StatusBadRequest, "invalid request body: want {\"role\":\"view\"} or {\"role\":\"admin\"}")
		return "", false
	}
	return body.Role, true
}

func (s *Server) handleListUsers(w http.ResponseWriter, _ *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	s.writeJson(w, map[string]any{"admin": store.AdminEmail(), "users": store.List()})
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	role, ok := readUserBody(w, r)
	if !ok {
		return
	}
	if err := store.Create(r.PathValue("email"), role); err != nil {
		writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	role, ok := readUserBody(w, r)
	if !ok {
		return
	}
	if err := store.Update(r.PathValue("email"), role); err != nil {
		writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	if err := store.Delete(r.PathValue("email")); err != nil {
		writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
