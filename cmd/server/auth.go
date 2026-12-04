package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

type authUser struct {
	ID       int64
	Username string
	Admin    bool
}

type authContextKey struct{}
type csrfContextKey struct{}

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)

func username(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

func passwordHash(password string) ([]byte, error) {
	if len(password) < 12 || len(password) > 72 {
		return nil, errors.New("password must be 12 to 72 bytes")
	}
	return bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func currentUser(r *http.Request) *authUser {
	u, _ := r.Context().Value(authContextKey{}).(*authUser)
	return u
}

func userID(ctx context.Context) int64 {
	u, _ := ctx.Value(authContextKey{}).(*authUser)
	if u == nil {
		return 0
	}
	return u.ID
}

func (a *App) canEdit(ctx context.Context, id int64) (bool, error) {
	u, _ := ctx.Value(authContextKey{}).(*authUser)
	if u == nil {
		return false, nil
	}
	var allowed bool
	err := a.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM tastings WHERE id=$1 AND (owner_id=$2 OR (owner_id IS NULL AND $3)))", id, u.ID, u.Admin).Scan(&allowed)
	return allowed, err
}

func runAdminCommand(ctx context.Context, db *pgxpool.Pool, args []string, input io.Reader) error {
	if len(args) != 2 || args[0] != "bootstrap-admin" {
		return errors.New("usage: tasting-journals bootstrap-admin USERNAME (password on stdin)")
	}
	name := username(args[1])
	if !usernamePattern.MatchString(name) {
		return errors.New("username must be 3-64 lowercase letters, digits, dots, underscores or hyphens")
	}
	password, err := bufio.NewReader(io.LimitReader(input, 74)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	hash, err := passwordHash(strings.TrimSuffix(strings.TrimSuffix(password, "\n"), "\r"))
	if err != nil {
		return err
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(74209131)"); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM app_users)").Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errors.New("bootstrap is only available before the first account is created")
	}
	if _, err := tx.Exec(ctx, "INSERT INTO app_users (username, password_hash, is_admin) VALUES ($1, $2, true)", name, string(hash)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	fmt.Println("Administrator created.")
	return nil
}

func (a *App) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: a.secureCookies, SameSite: http.SameSiteStrictMode, MaxAge: maxAge}
}

func (a *App) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "strict-origin")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		var user *authUser
		if c, err := r.Cookie("tj_session"); err == nil && len(c.Value) == 43 {
			var u authUser
			err := a.db.QueryRow(r.Context(), `SELECT u.id, u.username, u.is_admin FROM app_sessions s JOIN app_users u ON u.id=s.user_id WHERE s.token_hash=$1 AND s.expires_at > now()`, tokenHash(c.Value)).Scan(&u.ID, &u.Username, &u.Admin)
			if err == nil {
				user = &u
			} else if !errors.Is(err, pgx.ErrNoRows) {
				slog.Error("session lookup failed", "error", err)
				http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		token := ""
		if c, err := r.Cookie("tj_csrf"); err == nil && len(c.Value) == 43 {
			token = c.Value
		}
		if token == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			var err error
			token, err = randomToken()
			if err != nil {
				slog.Error("csrf token generation failed", "error", err)
				http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
				return
			}
			http.SetCookie(w, a.cookie("tj_csrf", token, 0))
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			origin := r.Header.Get("Origin")
			if origin == "" {
				origin = r.Header.Get("Referer")
			}
			parsed, err := url.Parse(origin)
			if err != nil || parsed.Host != r.Host || (parsed.Scheme != "https" && parsed.Scheme != "http") || (a.secureCookies && parsed.Scheme != "https") {
				http.Error(w, "invalid request origin", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			provided := r.Header.Get("X-CSRF-Token")
			if provided == "" && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				if err := r.ParseForm(); err != nil {
					http.Error(w, "invalid form", http.StatusBadRequest)
					return
				}
				provided = r.PostForm.Get("csrf")
			}
			if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(provided)) != 1 {
				http.Error(w, "invalid CSRF token", http.StatusForbidden)
				return
			}
		}
		path := r.URL.Path
		needsUser := path == "/logout" || path == "/tastings/new" || strings.HasSuffix(path, "/edit") || strings.HasPrefix(path, "/admin/") ||
			((strings.HasPrefix(path, "/tastings") || strings.HasPrefix(path, "/api/tastings")) && r.Method != http.MethodGet && r.Method != http.MethodHead)
		if needsUser && user == nil {
			if strings.HasPrefix(path, "/api/") {
				writeErrorStatus(w, http.StatusUnauthorized, "login required")
			} else {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
			}
			return
		}
		if strings.HasPrefix(path, "/admin/") && !user.Admin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		ctx := context.WithValue(r.Context(), authContextKey{}, user)
		ctx = context.WithValue(ctx, csrfContextKey{}, token)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "login.html", nil)
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	name := username(r.PostForm.Get("username"))
	var user authUser
	var hash string
	var locked bool
	err := a.db.QueryRow(r.Context(), `SELECT u.id,u.username,u.is_admin,u.password_hash,
		COALESCE((SELECT locked_until > now() FROM app_login_attempts WHERE username=$1),false)
		FROM app_users u WHERE u.username=$1`, name).Scan(&user.ID, &user.Username, &user.Admin, &hash, &locked)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		authError(w, "login lookup", err)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		hash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
	}
	passwordErr := bcrypt.CompareHashAndPassword([]byte(hash), []byte(r.PostForm.Get("password")))
	if err != nil || locked || passwordErr != nil {
		if usernamePattern.MatchString(name) {
			_, dbErr := a.db.Exec(r.Context(), `INSERT INTO app_login_attempts (username,failures,updated_at) VALUES ($1,1,now())
				ON CONFLICT (username) DO UPDATE SET failures=CASE WHEN app_login_attempts.updated_at < now()-interval '15 minutes' THEN 1 ELSE app_login_attempts.failures+1 END,
				locked_until=CASE WHEN app_login_attempts.updated_at >= now()-interval '15 minutes' AND app_login_attempts.failures >= 4 THEN now()+interval '15 minutes' ELSE NULL END, updated_at=now()`, name)
			if dbErr != nil {
				authError(w, "record login failure", dbErr)
				return
			}
		}
		http.Error(w, "invalid credentials or account temporarily locked", http.StatusUnauthorized)
		return
	}
	token, err := randomToken()
	if err != nil {
		authError(w, "generate session", err)
		return
	}
	tx, err := a.db.Begin(r.Context())
	if err != nil {
		authError(w, "start login", err)
		return
	}
	defer tx.Rollback(r.Context())
	if _, err = tx.Exec(r.Context(), "DELETE FROM app_login_attempts WHERE username=$1", name); err == nil {
		_, err = tx.Exec(r.Context(), "INSERT INTO app_sessions (token_hash,user_id,expires_at) VALUES ($1,$2,now()+interval '7 days')", tokenHash(token), user.ID)
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		authError(w, "create session", err)
		return
	}
	http.SetCookie(w, a.cookie("tj_session", token, 7*24*60*60))
	http.Redirect(w, r, "/tastings", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("tj_session")
	if err != nil {
		http.Error(w, "session missing", http.StatusBadRequest)
		return
	}
	if _, err := a.db.Exec(r.Context(), "DELETE FROM app_sessions WHERE token_hash=$1", tokenHash(c.Value)); err != nil {
		authError(w, "logout", err)
		return
	}
	http.SetCookie(w, a.cookie("tj_session", "", -1))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) invitationsPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "invitations.html", nil)
}

func (a *App) createInvitation(w http.ResponseWriter, r *http.Request) {
	token, err := randomToken()
	if err != nil {
		authError(w, "generate invitation", err)
		return
	}
	if _, err := a.db.Exec(r.Context(), "INSERT INTO app_invitations (token_hash,created_by,expires_at) VALUES ($1,$2,now()+interval '24 hours')", tokenHash(token), currentUser(r).ID); err != nil {
		authError(w, "create invitation", err)
		return
	}
	a.render(w, r, "invitations.html", map[string]string{"Token": token})
}

func (a *App) registerPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, "register.html", map[string]string{"Token": r.URL.Query().Get("token")})
}

func (a *App) register(w http.ResponseWriter, r *http.Request) {
	name, token := username(r.PostForm.Get("username")), r.PostForm.Get("token")
	if !usernamePattern.MatchString(name) || len(token) != 43 {
		http.Error(w, "invalid username or invitation", http.StatusBadRequest)
		return
	}
	hash, err := passwordHash(r.PostForm.Get("password"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tx, err := a.db.Begin(r.Context())
	if err != nil {
		authError(w, "start registration", err)
		return
	}
	defer tx.Rollback(r.Context())
	var invitation []byte
	err = tx.QueryRow(r.Context(), "UPDATE app_invitations SET used_at=now() WHERE token_hash=$1 AND used_at IS NULL AND expires_at > now() RETURNING token_hash", tokenHash(token)).Scan(&invitation)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "invalid or expired invitation", http.StatusBadRequest)
		return
	}
	if err == nil {
		_, err = tx.Exec(r.Context(), "INSERT INTO app_users (username,password_hash) VALUES ($1,$2)", name, string(hash))
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		authError(w, "register user", err)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func authError(w http.ResponseWriter, operation string, err error) {
	slog.Error(operation, "error", err)
	http.Error(w, "authentication operation failed", http.StatusInternalServerError)
}
