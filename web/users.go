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
	s.auth.Store(store)
}

func (s *Server) serveWithAuth(w http.ResponseWriter, r *http.Request) {
	if store := s.auth.Load(); store != nil {
		auth.Middleware(store)(s.router).ServeHTTP(w, r)
		return
	}
	s.router.ServeHTTP(w, r)
}

// pageAuthData is merged into every page's template data.
func (s *Server) pageAuthData(r *http.Request) map[string]any {
	store := s.auth.Load()
	if store == nil {
		return map[string]any{"AuthEnabled": false, "User": (*auth.User)(nil), "IsAdmin": true, "AdminEmail": ""}
	}
	data := map[string]any{"AuthEnabled": true, "User": (*auth.User)(nil), "IsAdmin": false, "AdminEmail": store.AdminEmail()}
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
	case errors.Is(err, auth.ErrExists):
		code = http.StatusConflict
	}
	auth.WriteJSONError(w, code, err.Error())
}

// usersStore returns the store, or writes 404 when logins are off.
func (s *Server) usersStore(w http.ResponseWriter) *auth.Store {
	store := s.auth.Load()
	if store == nil {
		auth.WriteJSONError(w, http.StatusNotFound, "logins are off")
	}
	return store
}

func readUserBody(w http.ResponseWriter, r *http.Request) (auth.Role, bool) {
	var body userBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeUserError(w, auth.ErrInvalidRole)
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
