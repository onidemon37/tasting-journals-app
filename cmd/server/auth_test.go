package main

import (
	"context"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAuthenticationAndJournalIsolation(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set TEST_DATABASE_URL to an isolated PostgreSQL test database")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	suffix, err := randomToken()
	if err != nil {
		t.Fatal(err)
	}
	schema := "auth_test_" + strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(suffix[:12], "-", "a"), "_", "b"))
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	initial, err := migrations.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(initial)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO tastings (name) VALUES ('Shared example')"); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, pool); err != nil {
		t.Fatalf("repeated startup migration: %v", err)
	}
	if err := runAdminCommand(ctx, pool, []string{"bootstrap-admin", "admin"}, strings.NewReader("a-long-admin-password\n")); err != nil {
		t.Fatal(err)
	}
	if err := runAdminCommand(ctx, pool, []string{"bootstrap-admin", "other"}, strings.NewReader("a-long-admin-password\n")); err == nil {
		t.Fatal("second bootstrap succeeded")
	}
	pages := make(map[string]*template.Template)
	for _, page := range []string{"home.html", "tastings.html", "tasting.html", "new-tasting.html", "edit-tasting.html", "login.html", "register.html", "invitations.html"} {
		pages[page] = template.Must(template.New(page).Funcs(template.FuncMap{"appName": func() string { return "Test" }, "csrf": func() string { return "" }, "currentUser": func() *authUser { return nil }}).ParseFS(templatesFS, "templates/layout.html", "templates/"+page))
	}
	server := httptest.NewServer((&App{db: pool, templates: pages}).routes())
	defer server.Close()
	newClient := func() *http.Client {
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	request := func(client *http.Client, method, path string, body io.Reader, contentType string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if method != http.MethodGet {
			req.Header.Set("Origin", server.URL)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(data)
	}
	csrfPattern := regexp.MustCompile(`name="csrf-token" content="([^"]+)"`)
	csrf := func(client *http.Client) string {
		t.Helper()
		code, body := request(client, "GET", "/login", nil, "")
		match := csrfPattern.FindStringSubmatch(body)
		if code != 200 || len(match) != 2 {
			t.Fatalf("cannot get CSRF token: %d %s", code, body)
		}
		return match[1]
	}
	post := func(client *http.Client, path string, form url.Values) (int, string) {
		t.Helper()
		form.Set("csrf", csrf(client))
		return request(client, "POST", path, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
	}
	login := func(client *http.Client, name, password string) {
		t.Helper()
		if code, body := post(client, "/login", url.Values{"username": {name}, "password": {password}}); code != http.StatusSeeOther {
			t.Fatalf("login: %d %s", code, body)
		}
	}
	admin, member, anon := newClient(), newClient(), newClient()
	loginResponse, err := anon.Get(server.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	loginResponse.Body.Close()
	if got := loginResponse.Header.Get("Referrer-Policy"); got != "strict-origin" {
		t.Fatalf("referrer policy = %q; browser forms need an origin without exposing invitation tokens", got)
	}
	login(admin, "admin", "a-long-admin-password")
	if code, body := request(admin, "GET", "/admin/invitations", nil, ""); code != 200 {
		t.Fatalf("invitations page: %d %s", code, body)
	}
	code, invitationPage := post(admin, "/admin/invitations", url.Values{})
	tokenMatch := regexp.MustCompile(`/register\?token=([A-Za-z0-9_-]+)`).FindStringSubmatch(invitationPage)
	if code != 200 || len(tokenMatch) != 2 {
		t.Fatalf("create invitation: %d %s", code, invitationPage)
	}
	token := tokenMatch[1]
	if code, body := post(member, "/register", url.Values{"username": {"member"}, "password": {"a-long-member-password"}, "token": {token}}); code != http.StatusSeeOther {
		t.Fatalf("register: %d %s", code, body)
	}
	if code, _ := post(anon, "/register", url.Values{"username": {"intruder"}, "password": {"another-long-password"}, "token": {token}}); code != http.StatusBadRequest {
		t.Fatalf("reused invitation: %d", code)
	}
	code, invitationPage = post(admin, "/admin/invitations", url.Values{})
	tokenMatch = regexp.MustCompile(`/register\?token=([A-Za-z0-9_-]+)`).FindStringSubmatch(invitationPage)
	if code != 200 || len(tokenMatch) != 2 {
		t.Fatal("could not create expiring invitation")
	}
	if _, err := pool.Exec(ctx, "UPDATE app_invitations SET expires_at=now()-interval '1 second' WHERE token_hash=$1", tokenHash(tokenMatch[1])); err != nil {
		t.Fatal(err)
	}
	if code, _ := post(anon, "/register", url.Values{"username": {"late"}, "password": {"another-long-password"}, "token": {tokenMatch[1]}}); code != http.StatusBadRequest {
		t.Fatalf("expired invitation returned %d", code)
	}
	login(member, "member", "a-long-member-password")
	if code, _ := request(member, "GET", "/admin/invitations", nil, ""); code != http.StatusForbidden {
		t.Fatalf("non-admin invitation access returned %d", code)
	}
	for _, item := range []struct {
		client *http.Client
		name   string
	}{{admin, "Admin private"}, {member, "Member private"}} {
		if code, body := post(item.client, "/tastings", url.Values{"name": {item.name}}); code != http.StatusSeeOther {
			t.Fatalf("create tasting: %d %s", code, body)
		}
	}
	if code, body := post(admin, "/tastings", url.Values{"name": {"Admin shared"}, "visibility": {"shared"}}); code != http.StatusSeeOther {
		t.Fatalf("admin shared creation: %d %s", code, body)
	}
	if code, _ := post(member, "/tastings", url.Values{"name": {"Forged shared"}, "visibility": {"shared"}}); code != http.StatusForbidden {
		t.Fatalf("member shared creation returned %d", code)
	}
	if code, _ := post(admin, "/tastings", url.Values{"name": {"Invalid"}, "visibility": {"unexpected"}}); code != http.StatusBadRequest {
		t.Fatalf("invalid visibility returned %d", code)
	}
	for _, item := range []struct {
		client *http.Client
		status int
	}{
		{admin, http.StatusCreated},
		{member, http.StatusForbidden},
	} {
		token := csrf(item.client)
		req, err := http.NewRequest(http.MethodPost, server.URL+"/api/tastings", strings.NewReader(`{"name":"API shared","shared":true}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", server.URL)
		req.Header.Set("X-CSRF-Token", token)
		res, err := item.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != item.status {
			t.Fatalf("API shared creation: got %d, want %d", res.StatusCode, item.status)
		}
	}
	for _, item := range []struct {
		client *http.Client
		path   string
		want   []string
		deny   []string
	}{
		{admin, "/tastings", []string{"Admin private"}, []string{"Shared example", "Admin shared", "Member private"}},
		{member, "/tastings", []string{"Member private"}, []string{"Shared example", "Admin shared", "Admin private"}},
		{anon, "/tastings", nil, []string{"Shared example", "Admin shared", "Admin private", "Member private"}},
		{admin, "/examples", []string{"Shared example", "Admin shared", "API shared"}, []string{"Admin private", "Member private"}},
		{member, "/examples", []string{"Shared example", "Admin shared", "API shared"}, []string{"Admin private", "Member private"}},
		{anon, "/examples", []string{"Shared example", "Admin shared", "API shared"}, []string{"Admin private", "Member private"}},
	} {
		code, body := request(item.client, "GET", item.path, nil, "")
		if code != http.StatusOK {
			t.Fatalf("%s returned %d", item.path, code)
		}
		for _, name := range item.want {
			if !strings.Contains(body, "<h2>"+name+"</h2>") {
				t.Fatalf("%s missing %s", item.path, name)
			}
		}
		for _, name := range item.deny {
			if strings.Contains(body, "<h2>"+name+"</h2>") {
				t.Fatalf("%s unexpectedly includes %s", item.path, name)
			}
		}
	}
	for _, item := range []struct {
		client *http.Client
		want   bool
	}{{admin, true}, {member, false}} {
		code, body := request(item.client, "GET", "/tastings/new", nil, "")
		if code != http.StatusOK || strings.Contains(body, `name="visibility"`) != item.want {
			t.Fatalf("visibility choice for admin=%v: %d", item.want, code)
		}
	}
	for _, item := range []struct {
		client *http.Client
		want   string
		deny   []string
	}{{admin, "Admin private", []string{"Member private"}}, {member, "Member private", []string{"Admin private"}}, {anon, "Shared example", []string{"Admin private", "Member private"}}} {
		code, body := request(item.client, "GET", "/api/tastings", nil, "")
		if code != 200 || !strings.Contains(body, item.want) || !strings.Contains(body, "Shared example") {
			t.Fatalf("unexpected journal: %d %s", code, body)
		}
		for _, denied := range item.deny {
			if strings.Contains(body, denied) {
				t.Fatalf("private tasting disclosed: %s", denied)
			}
		}
	}
	var adminID, memberID, exampleID, sharedID int64
	for name, id := range map[string]*int64{"Admin private": &adminID, "Member private": &memberID, "Shared example": &exampleID, "Admin shared": &sharedID} {
		if err := pool.QueryRow(ctx, "SELECT id FROM tastings WHERE name=$1", name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct {
		client *http.Client
		id     int64
	}{{admin, memberID}, {member, adminID}} {
		if code, _ := request(item.client, "GET", fmt.Sprintf("/tastings/%d", item.id), nil, ""); code != http.StatusNotFound {
			t.Fatalf("private detail returned %d", code)
		}
		if code, _ := post(item.client, fmt.Sprintf("/tastings/%d/delete", item.id), url.Values{}); code != http.StatusNotFound {
			t.Fatalf("cross-user delete returned %d", code)
		}
		if code, _ := request(item.client, "GET", fmt.Sprintf("/tastings/%d/edit", item.id), nil, ""); code != http.StatusNotFound {
			t.Fatalf("cross-user edit page returned %d", code)
		}
		if code, _ := post(item.client, fmt.Sprintf("/tastings/%d", item.id), url.Values{"name": {"stolen"}}); code != http.StatusNotFound {
			t.Fatalf("cross-user update returned %d", code)
		}
	}
	if code, _ := post(member, fmt.Sprintf("/tastings/%d/delete", exampleID), url.Values{}); code != http.StatusNotFound {
		t.Fatalf("member deleted example: %d", code)
	}
	if code, _ := post(member, fmt.Sprintf("/tastings/%d", sharedID), url.Values{"name": {"stolen"}}); code != http.StatusNotFound {
		t.Fatalf("member edited shared example: %d", code)
	}
	if code, _ := post(admin, fmt.Sprintf("/tastings/%d", sharedID), url.Values{"name": {"Shared updated"}}); code != http.StatusSeeOther {
		t.Fatalf("admin edit shared example: %d", code)
	}
	if code, _ := request(member, "POST", fmt.Sprintf("/tastings/%d/delete", memberID), strings.NewReader(""), "application/x-www-form-urlencoded"); code != http.StatusForbidden {
		t.Fatalf("missing CSRF returned %d", code)
	}
	if code, _ := post(member, fmt.Sprintf("/tastings/%d", memberID), url.Values{"name": {"Member updated"}}); code != http.StatusSeeOther {
		t.Fatalf("owner update returned %d", code)
	}
	if code, _ := post(admin, fmt.Sprintf("/tastings/%d/delete", exampleID), url.Values{}); code != http.StatusSeeOther {
		t.Fatalf("admin could not delete example: %d", code)
	}
	if code, _ := post(member, "/logout", url.Values{}); code != http.StatusSeeOther {
		t.Fatalf("logout: %d", code)
	}
	if code, body := request(member, "GET", "/api/tastings", nil, ""); code != 200 || strings.Contains(body, "Member updated") {
		t.Fatalf("logout still exposes private journal: %d %s", code, body)
	}
	if _, err := pool.Exec(ctx, "UPDATE app_sessions SET expires_at=now()-interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if code, body := request(admin, "GET", "/api/tastings", nil, ""); code != 200 || strings.Contains(body, "Admin private") {
		t.Fatalf("expired session still exposes private journal: %d %s", code, body)
	}
}
