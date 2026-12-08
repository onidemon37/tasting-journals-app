# Development Guide

`tasting-journals-app` is a reusable Go and PostgreSQL application for recording whisky and other tasting journals. Sociedade 67 is one possible deployment brand; the application name is configured at runtime.

## Requirements

For application development:

- Go 1.24 or newer
- Docker and Docker Compose
- `kubectl` for Kubernetes manifest validation
- Minikube or Kind for local Kubernetes testing

Install the pinned Go toolchain with:

```bash
make install-go
```

This uses `mise` when available, then Homebrew. If neither is installed, the Makefile keeps Go checks available through Docker.

The host Go toolchain is optional when Docker is available. The Dockerfile can build and test the application using the Go builder image.

## Run with Docker Compose

Start the application and PostgreSQL together:

```bash
docker compose up --build
```

The application listens on:

```text
http://127.0.0.1:8080
```

Useful URLs:

- Journal: <http://127.0.0.1:8080/tastings>
- New tasting: <http://127.0.0.1:8080/tastings/new>
- Health: <http://127.0.0.1:8080/healthz>
- Readiness: <http://127.0.0.1:8080/readyz>

Stop the stack:

```bash
docker compose down
```

The Compose PostgreSQL volume persists local data. Remove it when a clean database is required:

```bash
docker compose down -v
```

The credentials in `docker-compose.yml` are development-only and must not be reused in production.

## Accounts and journal privacy

The application displays shared example tastings to visitors. Signed-in users can create and manage
their own private tastings; even administrators cannot view another user's private tastings.
Shared examples appear separately from personal journals. Administrators can choose a private tasting
or a shared example when creating an entry; only administrators can edit or delete shared examples.
Administrators can also create single-use invitations valid for 24 hours. An entry's visibility cannot
be changed after creation.

**Before upgrading an existing database:** all tastings created before accounts are installed become
public shared examples. Remove any non-example data or migrate it to an owner before making the app
accessible to others. Back up the database first. Do not roll back to an older application image after
adding private tastings: older versions do not enforce ownership and can expose them.

After starting the new application, create the first administrator once. The command reads the password
from standard input; it must be 12–72 bytes. For a local Compose instance, for example:

```bash
read -rs -p "Administrator password: " ADMIN_PASSWORD; echo
printf '%s\n' "$ADMIN_PASSWORD" | docker compose exec -T app /tasting-journals bootstrap-admin admin
unset ADMIN_PASSWORD
```

In Kubernetes, replace the `docker compose exec` command with
`kubectl -n tasting-journals exec -i deploy/tasting-journals -- /tasting-journals bootstrap-admin admin`.
Bootstrap only works before any account exists. Sign in, open **Invitations**, and share the generated
link privately. The invitee chooses a username and password; invitation links expire after 24 hours
and cannot be reused. Passwords are hashed, and sessions expire after seven days or on logout.
Account recovery, invitation revocation and session administration are not yet implemented.

Cookies are secure by default and require HTTPS. The Compose and optional local Kubernetes examples set
`AUTH_SECURE_COOKIES=false` for local HTTP development only. On a home-cluster port-forward, explicitly
set this on the application Deployment if needed; revert it and use HTTPS before exposing the app.
An HTTP connection and its cookies are not suitable for untrusted networks.

## Configuration

Copy `.env.example` for local reference. The main settings are:

```text
DATABASE_URL
APP_ADDRESS
APP_NAME
AUTH_SECURE_COOKIES
```

`APP_NAME` controls the runtime brand. For example:

```text
APP_NAME=Sociedade 67
```

A different deployment can use the same application image with another name.

## Application API

The Go service provides the routes below. Reads return public examples plus the authenticated user's
private tastings. Writes require a session cookie, a CSRF token in `X-CSRF-Token`, and an `Origin` or
`Referer` matching the application host. A browser page exposes the CSRF token in its `csrf-token` meta tag.
An administrator can set `"shared": true` when creating a tasting through the API. Omit it for a private
entry. The list API continues to return both shared examples and the authenticated user's entries.

```text
GET    /api/tastings?q=term
POST   /api/tastings
GET    /api/tastings/{id}
PUT    /api/tastings/{id}
DELETE /api/tastings/{id}
```

## Database

The application connects to PostgreSQL using `DATABASE_URL` and applies the initial and authentication
schemas on startup. The schemas are in:

```text
cmd/server/migrations/001_initial.sql
cmd/server/migrations/002_auth.sql
```

Tasting records are stored in PostgreSQL. They are not stored in Git and must not be added to the repository.

## Tests and validation

Run application checks with Docker when Go is not installed locally:

```bash
docker run --rm \
  -v "$PWD":/src \
  -w /src \
  golang:1.24-alpine \
  sh -c 'go test ./... && go vet ./... && go build ./cmd/server'
```

The equivalent Makefile commands are:

```bash
make lint
make test
make build
make image-build
make docker-test
make k8s-validate
```

For the authentication integration test, provide `TEST_DATABASE_URL` pointing to an isolated PostgreSQL
database where the test user can create and drop a schema:

```bash
TEST_DATABASE_URL='<test database URL>' go test ./cmd/server -run TestAuthenticationAndJournalIsolation
```

Build the production image:

```bash
docker build -t tasting-journals-app:local .
```

## Kubernetes manifests

The reusable Kubernetes base, when present, is rendered from:

```bash
kubectl kustomize deploy/base
```

Development, lab, and production overlays and optional routing examples are documented in
[deploy/README.md](../deploy/README.md). Run `make k8s-validate` to render all deployment entry points.

The optional local PostgreSQL and application environment is rendered from:

```bash
kubectl kustomize optional/local-kubernetes
```

The optional environment is intended for Minikube or Kind only. It should create PostgreSQL and application resources together and use development-only credentials.

For Minikube, load a local image with:

```bash
minikube image load tasting-journals-app:local
```

For Kind:

```bash
kind load docker-image tasting-journals-app:local
```

Apply the optional environment:

```bash
kubectl apply -k optional/local-kubernetes
kubectl rollout status deployment/postgres -n tasting-journals-local
kubectl rollout status deployment/tasting-journals -n tasting-journals-local
```

## CI and releases

The repository uses GitHub Actions for:

- application linting and tests
- Go build validation
- Docker image publishing to GHCR
- semantic releases with Release Please
- dependency updates with Dependabot

Use Conventional Commits:

```text
feat: add tasting filters
fix: validate rating bounds
docs: improve local setup
chore: update CI configuration
```

Typical version behavior:

```text
fix:  v0.1.1
feat: v0.2.0
feat!: v1.0.0
```

Release Please generates `CHANGELOG.md` through a release pull request. Do not manually edit generated release metadata or commit production secrets.

## Production principles

- Keep `APP_NAME` and deployment-specific values outside reusable application code.
- Keep database credentials in the cluster secret-management system.
- Do not expose PostgreSQL directly to the public network.
- Protect write routes with authentication before production exposure.
- Keep `/healthz` and `/readyz` available for Kubernetes probes.
- Pin production image tags or digests; do not use `latest` as the deployment identifier.
