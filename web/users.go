package web

import (
	"encoding/json"
	"errors"
	"net/http"

	"lmon/auth"
)

// SetAuth turns on logins: every request goes through auth.Middleware.
// Call it before Start.
func (s *Server) SetAuth(store *auth.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auth = store
	s.httpServer.Handler = LoggingHandler(auth.Middleware(store)(s.router))
}

// pageAuthData is merged into every page's template data.
func (s *Server) pageAuthData(r *http.Request) map[string]any {
	if s.auth == nil {
		return map[string]any{"AuthEnabled": false, "User": (*auth.User)(nil), "IsAdmin": true, "AdminEmail": ""}
	}
	data := map[string]any{"AuthEnabled": true, "User": (*auth.User)(nil), "IsAdmin": false, "AdminEmail": s.auth.AdminEmail()}
	if u, ok := auth.UserFromContext(r.Context()); ok {
		data["User"] = &u
		data["IsAdmin"] = u.Role == auth.RoleAdmin
	}
	return data
}

type userBody struct {
	Role auth.Role `json:"role"`
}

func (s *Server) writeUserError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, auth.ErrInvalidEmail), errors.Is(err, auth.ErrInvalidRole):
		code = http.StatusBadRequest
	case errors.Is(err, auth.ErrProtected):
		code = http.StatusForbidden
	case errors.Is(err, auth.ErrNotFound):
		// Not 404: LoggingHandler turns every 404 into a redirect to the
		// HTML 404 page, which fetchJson can't read as an error.
		code = http.StatusGone
	case errors.Is(err, auth.ErrExists):
		code = http.StatusConflict
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": err.Error()})
}

// usersStore returns the store, or writes 404 when logins are off.
func (s *Server) usersStore(w http.ResponseWriter) *auth.Store {
	if s.auth == nil {
		http.NotFound(w, nil)
		return nil
	}
	return s.auth
}

func (s *Server) readUserBody(w http.ResponseWriter, r *http.Request) (auth.Role, bool) {
	var body userBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeUserError(w, auth.ErrInvalidRole)
		return "", false
	}
	return body.Role, true
}

// handleListUsers: GET /api/users
func (s *Server) handleListUsers(w http.ResponseWriter, _ *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	s.writeJson(w, map[string]any{"admin": store.AdminEmail(), "users": store.List()})
}

// handleCreateUser: POST /api/users/{email} {"role":"view"}
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	role, ok := s.readUserBody(w, r)
	if !ok {
		return
	}
	if err := store.Create(r.PathValue("email"), role); err != nil {
		s.writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// handleUpdateUser: PUT /api/users/{email} {"role":"admin"}
func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	role, ok := s.readUserBody(w, r)
	if !ok {
		return
	}
	if err := store.Update(r.PathValue("email"), role); err != nil {
		s.writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// handleDeleteUser: DELETE /api/users/{email}
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	store := s.usersStore(w)
	if store == nil {
		return
	}
	if err := store.Delete(r.PathValue("email")); err != nil {
		s.writeUserError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
