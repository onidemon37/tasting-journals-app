# Deploying tasting journals to Kubernetes

The Kustomize base provides the application Deployment, ClusterIP Service and PodDisruptionBudget. It
expects PostgreSQL and a `tasting-journal-db-app` Secret with a `DATABASE_URL` key. The init container
also expects a TCP endpoint named `postgres` on port 5432 in the application's namespace; provide a Service
with that name even if the database is external. The application runs its embedded schema migration at startup.
The base retains the existing pinned image; select a verified, current image before deploying.

The `dev` and `prod` overlays create the `tasting-journals` namespace with restricted Pod Security. They use
the same namespace and are alternatives, not isolated environments; customize the namespace if both are needed.
The base remains namespace-neutral for `optional/local-kubernetes/`.

```text
deploy/
  base/                   Deployment, Service, PodDisruptionBudget
  components/namespace/   restricted namespace for the overlays
  components/httproute/   example Gateway API HTTPRoute
  components/ingress/     example classic Ingress
  components/scheduling/  example node affinity and tolerations
  overlays/dev/           development overlay
  overlays/lab/           locally loaded image and NodePort
  overlays/local-https/   localhost TLS proxy and secure cookies
  overlays/prod/          production image pin
```

## Deploy

Provision PostgreSQL, the `postgres` Service, and the database Secret separately. Use the actual database URL
in the Secret; do not commit credentials. For example, create the namespace and create the Secret from a
protected local file containing the URL:

```sh
kubectl create namespace tasting-journals --dry-run=client -o yaml | kubectl apply -f -
kubectl -n tasting-journals create secret generic tasting-journal-db-app \
  --from-file=DATABASE_URL=/path/to/database-url
kubectl kustomize deploy/overlays/prod
kubectl apply -k deploy/overlays/prod
kubectl -n tasting-journals rollout status deploy/tasting-journals
kubectl -n tasting-journals port-forward svc/tasting-journals 8080:80
```

Update the image tag in `overlays/prod/kustomization.yaml` when promoting a verified image. GHCR access
may require a namespace-local image pull secret configured on the Deployment or its service account.
The dev and lab overlays expect an existing CloudNativePG cluster named `tasting-journal-db`, its primary
Service `tasting-journal-db-rw`, and the operator-generated `tasting-journal-db-app` Secret's `uri` key.
They do not create the database. Change the dev patch if your cluster has a different name.
The lab overlay uses `tasting-journals-app:dev` with pull policy `Never` and exposes NodePort 30080;
build and load the image on each eligible node first. Dev uses a ClusterIP Service and port-forwarding.
For a disposable local PostgreSQL example, see [optional/local-kubernetes](../optional/local-kubernetes/README.md).

Both overlays retain one replica and use a Recreate rollout to avoid overlapping pods during normal updates,
because each pod runs migrations at startup. This causes downtime during rollouts. The PDB allows disruption
and does not provide high availability. Before scaling or running another deployment against the same database,
implement and test safe concurrent migrations and adjust the PDB and rollout policy.

## Database backups

The app overlays do not configure backups. A persistent volume protects data across pod restarts but is
not a backup. Configure scheduled PostgreSQL backups and WAL archiving on the CloudNativePG cluster through
the repository that manages the database, using the platform's storage and secret-management conventions.

Choose a backup destination separate from the database volume, set retention and protect its credentials.
Monitor backup and WAL-archive failures. Restore a backup into a separate test cluster, check that tasting
records are readable, and repeat the restore test regularly. Do not restore over the running database.
Until a successful backup and restore are verified, do not treat the database as protected.

## Optional exposure and scheduling

The HTTPRoute, Ingress and scheduling components are examples and are not enabled by default. Edit their
placeholder Gateway, host, TLS, node labels and tolerations before adding the desired component to an overlay.
HTTPRoute requires Gateway API CRDs and an existing Gateway whose listener permits routes from the application
namespace. Ingress requires an appropriate controller and TLS configuration.

The authentication-enabled application requires HTTPS for secure session cookies. The dev and lab
overlays do not enable HTTPS; keep them private and use port-forwarding until a protected route is
configured. See [the development guide](../docs/DEVELOPMENT.md#accounts-and-journal-privacy) for
administrator bootstrap and the treatment of existing tastings before upgrading. Existing pinned images
may predate authentication; verify the image version before relying on these protections.

## Local HTTPS

The `local-https` overlay adds a TLS proxy with a ClusterIP Service and enables secure cookies. It
uses the dev overlay's image and existing CloudNativePG database; it does not provision PostgreSQL.
Select the intended Kubernetes context and provision the namespace and database prerequisites described
above before deploying. It expects a `tasting-journals-local-https` TLS Secret containing a certificate
and private key valid for `localhost`. Create that Secret once before applying the overlay:

```sh
kubectl -n tasting-journals create secret tls tasting-journals-local-https \
  --cert=/path/to/localhost.crt --key=/path/to/localhost.key
make k8s-validate
kubectl apply -k deploy/overlays/local-https
kubectl -n tasting-journals rollout status deploy/tasting-journals-local-https
kubectl -n tasting-journals rollout status deploy/tasting-journals
kubectl -n tasting-journals port-forward svc/tasting-journals-local-https 8443:443
```

Install the certificate authority's **certificate** in the client operating system or browser trust
store, then open <https://localhost:8443>. Verify the connection with
`curl --fail https://localhost:8443/healthz`; do not use `-k`, which bypasses certificate verification.
Firefox may require its own CA trust configuration. The port-forward must remain running while accessing
the app. Reapply the `local-https` overlay for updates: applying the plain dev overlay can remove the
secure-cookie setting.

Never commit or share the CA private key or the localhost private key. The TLS proxy terminates HTTPS;
its connection to the app Service inside the cluster is HTTP, and the plain HTTP ClusterIP remains
reachable inside the cluster. Do not expose it directly. For Cloudflare or other external access, use a
properly configured ingress, DNS and publicly trusted certificate instead of this localhost-only
certificate.
