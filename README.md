# DBA Toolbox

This image provides a long-running Kubernetes toolbox pod with PostgreSQL and
MinIO clients preconfigured from a Kubernetes Secret.

The Kubernetes workload is a `StatefulSet` with a `volumeClaimTemplates` entry.
Kubernetes dynamically provisions the `/work` volume through the
`rook-cephfs` storage class.

## Included Tools

- `bash`
- `mc` / `mcli`, the MinIO client
- `psql`, `pg_dump`, and other PostgreSQL client tools
- `kubectl` and the `dba-toolbox` automation commands
- `tar`, `gzip`, `coreutils`, and timezone data

The `gzip` and `gunzip` commands are provided by Alpine's BusyBox applets;
the image does not install the separate GNU gzip package.

Azure CLI is intentionally not included.

## Kubernetes Resources

The rendered manifests include:

- `Secret/dba-toolbox-connections`
- `StatefulSet/dba-toolbox`

The StatefulSet creates one PVC from this claim template:

```yaml
volumeClaimTemplates:
  - metadata:
      name: toolbox-work
    spec:
      accessModes:
        - ReadWriteMany
      storageClassName: rook-cephfs
      resources:
        requests:
          storage: 100Gi
```

For pod `dba-toolbox-0`, Kubernetes creates a PVC named:

```text
toolbox-work-dba-toolbox-0
```

## Connection Secret

Manage MinIO aliases and PostgreSQL services through
`k8s/secret.yaml`.

The entrypoint supports any number of connections using indexed environment
variables:

```text
MINIO_0_*
MINIO_1_*
MINIO_2_*

POSTGRES_0_*
POSTGRES_1_*
POSTGRES_2_*
```

## Custom CA bundle

The chart accepts a complete PEM-encoded CA bundle through `caBundle`, or
multiple certificate keys from existing ConfigMaps and Secrets:

```yaml
caBundle: |
  -----BEGIN CERTIFICATE-----
  MIID...
  -----END CERTIFICATE-----
```

Example using multiple external sources:

```yaml
caSources:
  - type: configMap
    name: company-root-ca
  - type: secret
    name: partner-root-ca
    key: partner.crt
```

`key` is optional. When omitted, every key/file in that ConfigMap or Secret is
projected into the certificate directory; when provided, only that key is
projected.

Use `BEGIN CERTIFICATE` blocks for CA certificates; a public-key-only PEM is
not a CA certificate. Include the public roots required by your endpoints as
well as private or corporate roots, because this bundle is used as the active
trust bundle for clients that honor `SSL_CERT_FILE`.

When configured, the chart:

- creates a ConfigMap containing `caBundle`, when that value is used, and
  projects all configured sources into the certificate directory;
- mounts the sources read-only at `/etc/dba-toolbox/ca-sources`;
- splits PEM bundles containing multiple certificates into individual files
  under Alpine's `/usr/local/share/ca-certificates` directory and copies them
  into the writable `$MC_CONFIG_DIR/certs/CAs` directory as the application user;
- runs `update-ca-certificates` during container startup as the unprivileged
  `backup` user, updating the writable `/etc/ssl/certs` directory; and
- sets `SSL_CERT_FILE` to the regenerated `/etc/ssl/certs/ca-certificates.crt`
  bundle.

Example:

```sh
helm upgrade --install dba-toolbox ./helm-charts/dba-toolbox \
  --set-file caBundle=corporate-ca-bundle.pem
```

The bundle is stored in a ConfigMap because CA certificates are public
material. If organizational policy requires Secret storage, use your platform
secret-management or GitOps tooling to generate the ConfigMap rather than
putting private keys in this value; private keys must never be included in the
bundle.

You can either set `MINIO_COUNT` / `POSTGRES_COUNT`, or omit the counts and let
the entrypoint discover configured indexes from the environment.

### MinIO Variables

Required per MinIO instance:

```text
MINIO_<N>_ALIAS
MINIO_<N>_ENDPOINT
MINIO_<N>_ACCESS_KEY
MINIO_<N>_SECRET_KEY
```

Optional per MinIO instance:

```text
MINIO_<N>_API   # defaults to S3v4
MINIO_<N>_PATH  # defaults to auto
```

Example:

```yaml
stringData:
  MINIO_COUNT: "2"

  MINIO_0_ALIAS: minio-a
  MINIO_0_ENDPOINT: http://minio-a:9000
  MINIO_0_ACCESS_KEY: CHANGE_ME
  MINIO_0_SECRET_KEY: CHANGE_ME
  MINIO_0_API: S3v4
  MINIO_0_PATH: auto

  MINIO_1_ALIAS: minio-b
  MINIO_1_ENDPOINT: http://minio-b:9000
  MINIO_1_ACCESS_KEY: CHANGE_ME
  MINIO_1_SECRET_KEY: CHANGE_ME
```

At startup, the container runs `mc alias set` for each configured instance.

Use the aliases inside the pod:

```sh
mc ls minio-a
mc cp ./dump.sql minio-b/backups/dump.sql
```

### PostgreSQL Variables

Required per PostgreSQL connection:

```text
POSTGRES_<N>_SERVICE
POSTGRES_<N>_HOST
POSTGRES_<N>_DATABASE
POSTGRES_<N>_USER
POSTGRES_<N>_PASSWORD
```

Optional per PostgreSQL connection:

```text
POSTGRES_<N>_PORT     # defaults to 5432
POSTGRES_<N>_SSLMODE  # omitted unless set
POSTGRES_<N>_SSLROOTCERT  # optional CA file for field-based connections
```

Example:

```yaml
stringData:
  POSTGRES_COUNT: "2"

  POSTGRES_0_SERVICE: app
  POSTGRES_0_HOST: postgres-app
  POSTGRES_0_PORT: "5432"
  POSTGRES_0_DATABASE: app
  POSTGRES_0_USER: postgres
  POSTGRES_0_PASSWORD: CHANGE_ME

  POSTGRES_1_SERVICE: analytics
  POSTGRES_1_HOST: postgres-analytics
  POSTGRES_1_PORT: "5432"
  POSTGRES_1_DATABASE: analytics
  POSTGRES_1_USER: postgres
  POSTGRES_1_PASSWORD: CHANGE_ME
```

At startup, the container writes:

- `/home/backup/.pg_service.conf`
- `/home/backup/.pgpass`

Use the services inside the pod:

```sh
psql service=app
pg_dump service=analytics --format=custom --file=/work/analytics.dump
```

Set `POSTGRES_<N>_SSLMODE=require` for a PostgreSQL service that needs TLS
without server certificate verification. For a one-off connection, pass the
mode in the connection string.

```sh
psql 'host=postgres.example.com dbname=app user=backup sslmode=require'
pg_dump 'host=postgres.example.com dbname=app user=backup sslmode=require' \
  --format=custom --file=/work/app.dump
```

The chart sets `PGSSLROOTCERT` to `/etc/dba-toolbox/postgres-root.crt`, a path
with no certificate by default. With `sslmode=require`, libpq checks the
certificate chain if a root CA file exists at the selected path. Set
`postgresSslRootCert: /etc/ssl/certs/ca-certificates.crt` in the Helm values
to use the system bundle for PostgreSQL, or set `postgresSslRootCert: ""` to
use libpq's default `~/.postgresql/root.crt` lookup. For a one-off connection
that needs certificate and hostname verification, use `sslmode=verify-full`
with `sslrootcert=/etc/ssl/certs/ca-certificates.crt`.

## Deploy

The Helm chart is the recommended deployment method:

```sh
helm upgrade --install dba-toolbox helm-charts/dba-toolbox \
  --namespace dba-toolbox --create-namespace \
  --set image.repository=registry.example.com/backup-tools \
  --set image.tag=latest
```

Set connection credentials in a private values file, or map individual
connections to native Kubernetes Secrets. The chart creates two separate
claims by default:

- `toolbox-work-<pod>` is the work workspace and can be replaced or resized.
- `toolbox-config-<pod>` stores MinIO aliases, S3 bucket mappings, and
  PostgreSQL client files. Both claims are StatefulSet volume-claim templates,
  and the StatefulSet retention policy keeps them when the workload is deleted
  or scaled down.

The default pod meets Restricted Pod Security requirements: UID/GID 65532,
`runAsNonRoot`, `allowPrivilegeEscalation: false`, all capabilities dropped,
and `RuntimeDefault` seccomp. There are no root init containers. The root
filesystem remains writable so the non-root entrypoint can refresh the CA store;
Restricted PSA does not require a read-only root filesystem.

Volume access relies on `fsGroup: 65532` and `fsGroupChangePolicy: Always` where
supported by the storage driver. Storage must provide group-writable volumes.
CA sources are mounted outside the PVC; the application creates its own
`mc/certs/CAs` directories and copies certificates there. This avoids a nested
CA mount creating root-owned parents inside the MinIO configuration directory
on first startup. No privileged permission-repair hook is used.

The configuration Secret remains the source of truth. On every startup the
entrypoint reconciles managed aliases and atomically regenerates PostgreSQL
files, so edits to the Secret take effect without leaving removed connections
behind. S3 bucket mappings are written to `/config/home/.s3-buckets` as
`alias=bucket` entries.

To resize the work workspace, resize the generated PVC directly after
confirming that the StorageClass allows expansion:

```sh
kubectl get storageclass rook-cephfs \
  -o jsonpath='{.allowVolumeExpansion}{"\\n"}'
kubectl patch pvc toolbox-work-dba-toolbox-0 \
  -p '{"spec":{"resources":{"requests":{"storage":"200Gi"}}}}'
```

The chart also keeps the existing manifests available for compatibility:

Render the manifests:

```sh
kubectl kustomize k8s
```

Apply them:

```sh
kubectl apply -k k8s
```

Open a shell in the toolbox:

```sh
kubectl exec -it statefulset/dba-toolbox -- bash
```

### Connection setup with native Kubernetes Secrets

The chart supports two connection modes:

1. Define connection values directly. The chart creates
   `<release>-connections`.
2. Set `existingSecret.name` on a connection and map its fields to a native
   Secret deployed through `extraObjects`.

Connections are maps, not lists. The map key is the default MinIO alias or
PostgreSQL service name. Keys are sorted before the chart assigns the internal
numeric environment indexes, so the entrypoint remains compatible with the
existing `MINIO_<N>_*` and `POSTGRES_<N>_*` variables. An explicit `alias` or
`service` field can override the map key when needed.

The second mode is useful when connection Secrets are managed as Kubernetes
manifests by a separate process. Set the chart values like this:

```yaml
connections:
  minio:
    primary-s3:
      api: S3v4
      path: auto
      existingSecret:
        name: s3-credentials
        endpointKey: endpoint
        accessKeyKey: accessKey
        secretKeyKey: secretKey
        bucketKey: bucket
  postgres:
    app:
      existingSecret:
        name: app-postgres-credentials
        userKey: username
        passwordKey: password
        databaseKey: database
        connectingStringKey: connectionString

extraObjects:
  - apiVersion: v1
    kind: Secret
    metadata:
      name: s3-credentials
    type: Opaque
    stringData:
      endpoint: https://s3.example.com
      accessKey: replace-me
      secretKey: replace-me
      bucket: database-backups
  - apiVersion: v1
    kind: Secret
    metadata:
      name: app-postgres-credentials
    type: Opaque
    stringData:
      username: backup
      password: replace-me
      database: app
      connectionString: postgresql://backup:replace-me@postgres-app:5432/app?sslmode=require
```

Deploy it with:

```sh
helm upgrade --install dba-toolbox helm-charts/dba-toolbox \
  --namespace dba-toolbox --create-namespace \
  --values connections-values.yaml
```

The chart still creates one generated Secret containing the indexed connection
environment variables. Per-connection `existingSecret` mappings override the
selected generated values with `secretKeyRef` values. The `name` must refer to
the Secret created in `extraObjects` (or to a Secret already present in the
namespace).

An empty `existingSecret` object, or an object with an empty `name`, disables
Secret-backed mapping for that connection and uses its regular values instead.
When a Secret name is set, the default S3 keys are `endpoint`, `accessKey`,
`secretKey`, and `bucket`; override them only when the Secret uses different
names. The default PostgreSQL keys are `username`, `password`, and `database`.

S3-compatible connection values are:

```text
MINIO_<N>_ALIAS       required; the name used by `mc`
MINIO_<N>_ENDPOINT    required; S3-compatible endpoint
MINIO_<N>_ACCESS_KEY  required
MINIO_<N>_SECRET_KEY  required
MINIO_<N>_API         optional; defaults to S3v4
MINIO_<N>_PATH        optional; defaults to auto
MINIO_<N>_BUCKET      optional; persisted as alias=bucket
```

For native Secret-backed S3 values, use this structure inside the connection:

```yaml
existingSecret:
  name: s3-credentials
  endpointKey: endpoint
  accessKeyKey: accessKey
  secretKeyKey: secretKey
  bucketKey: bucket
```

The key fields are optional when those defaults match the Secret. This is
equivalent to the shorter form:

```yaml
existingSecret:
  name: s3-credentials
```

Use an S3 connection inside the pod as `mc ls primary-s3` or
`mc cp file.dump primary-s3/database-backups/`. Bucket mappings are also
persisted in `/config/home/.s3-buckets` for automation that needs the default
bucket associated with each alias.

PostgreSQL connection values are:

```text
POSTGRES_<N>_SERVICE    required; value used by `psql service=...`
POSTGRES_<N>_HOST       required
POSTGRES_<N>_PORT       optional; defaults to 5432
POSTGRES_<N>_DATABASE    required
POSTGRES_<N>_USER       required
POSTGRES_<N>_PASSWORD   required
POSTGRES_<N>_SSLMODE    optional
POSTGRES_<N>_SSLROOTCERT optional CA file for field-based connections
```

For PostgreSQL connections configured with individual fields, set
`connections.postgres.<name>.sslmode: require` to require TLS. MinIO can use
`caBundle` or `caSources` alongside this setting. To verify a specific
PostgreSQL service using the system bundle, set its `sslmode: verify-full`
and `sslrootcert: /etc/ssl/certs/ca-certificates.crt`. The per-service CA path
takes precedence over `postgresSslRootCert`.

For native Secret-backed PostgreSQL values, use this structure:

```yaml
existingSecret:
  name: some-k8s-secret
  passwordKey: password
  userKey: username
  databaseKey: database
  connectingStringKey: connectionString
```

For the normal host/database/user/password form, only the `name` is needed
when the Secret uses the default keys:

```yaml
existingSecret:
  name: app-postgres-credentials
```

`connectingStringKey` is optional. When present, the referenced value is used
as the PostgreSQL service connection string and host/database/user/password do
not need to be supplied in Helm values. Otherwise, map the individual fields.

The entrypoint generates `/config/home/.pg_service.conf` and
`/config/home/.pgpass`. Use the configured service names with
`psql service=app` or `pg_dump service=analytics --format=custom
--file=/work/analytics.dump`.

For production, avoid committing credentials in a values file. If a Secret is
created outside Helm, use the same `existingSecret` mapping without adding it
to `extraObjects`. If it is managed with the chart, protect the values file and
use `stringData` or encrypted-secrets tooling. A change to chart-managed
`extraObjects` or generated connection values rolls the pod automatically; for
an externally modified Secret, run `kubectl rollout restart statefulset/dba-toolbox`.

### External Secrets Operator

External Secrets Operator can hydrate the native target Secrets used by the
chart. The operator and its `SecretStore` or `ClusterSecretStore` must already
be installed. Add `ExternalSecret` resources to `extraObjects`, and set each
connection's `existingSecret.name` to the target Secret name:

```yaml
connections:
  minio:
    primary-s3:
      existingSecret:
        name: dba-toolbox-s3
        endpointKey: endpoint
        accessKeyKey: accessKey
        secretKeyKey: secretKey
        bucketKey: bucket
  postgres:
    app:
      existingSecret:
        name: dba-toolbox-postgres
        userKey: username
        passwordKey: password
        databaseKey: database
        connectingStringKey: connectionString

extraObjects:
  - apiVersion: external-secrets.io/v1
    kind: ExternalSecret
    metadata:
      name: dba-toolbox-s3
    spec:
      refreshInterval: 1h
      secretStoreRef:
        name: production-store
        kind: ClusterSecretStore
      target:
        name: dba-toolbox-s3
        creationPolicy: Owner
      data:
        - secretKey: endpoint
          remoteRef:
            key: production/backup/s3/endpoint
        - secretKey: accessKey
          remoteRef:
            key: production/backup/s3/access-key
        - secretKey: secretKey
          remoteRef:
            key: production/backup/s3/secret-key
        - secretKey: bucket
          remoteRef:
            key: production/backup/s3/bucket

  - apiVersion: external-secrets.io/v1
    kind: ExternalSecret
    metadata:
      name: dba-toolbox-postgres
    spec:
      refreshInterval: 1h
      secretStoreRef:
        name: production-store
        kind: ClusterSecretStore
      target:
        name: dba-toolbox-postgres
        creationPolicy: Owner
      data:
        - secretKey: username
          remoteRef:
            key: production/backup/postgres/username
        - secretKey: password
          remoteRef:
            key: production/backup/postgres/password
        - secretKey: database
          remoteRef:
            key: production/backup/postgres/database
        - secretKey: connectionString
          remoteRef:
            key: production/backup/postgres/connection-string
```

Use `apiVersion: external-secrets.io/v1beta1` instead if that is the API
version installed by the External Secrets Operator in your cluster. The
operator creates `dba-toolbox-s3` and `dba-toolbox-postgres`; the chart then
reads those native Secrets using `secretKeyRef`. If an ExternalSecret refresh
changes credentials, restart the StatefulSet to force the entrypoint to
reconcile the persisted aliases and PostgreSQL files:

```sh
kubectl rollout restart statefulset/dba-toolbox -n dba-toolbox
```

### Chart releases and CI

CI runs for bare SemVer tags only, for example `0.0.3` or `1.2.3`. Tags with a
leading `v`, such as `v1.2.3`, do not trigger the release workflow.

Before creating a release tag, update both `version` and `appVersion` in
`helm-charts/dba-toolbox/Chart.yaml` to the exact tag value:

```yaml
version: 0.0.3
appVersion: "0.0.3"
```

The workflow verifies this 1:1 match, builds and publishes the image, packages
the chart, and publishes it to the GHCR OCI repository:

```text
oci://ghcr.io/<owner>/helm-charts/dba-toolbox
```

The CI flow is:

```text
validate chart and shell
        ↓
build one local quarantine image
        ↓
Trivy source and image scans
        ↓
promote the exact scanned image digest to release tags
        ↓
sign the published image
        ├── prune old image artifacts
        └── publish the Helm chart for SemVer tags
```

Pull requests run validation and scans but do not publish. Branch pushes to
`main` publish the image and run cleanup. Bare SemVer tag pushes additionally
publish the matching Helm chart. The image is built only once; publishing
retags and pushes the local image that already passed the Trivy scan.

Install a published chart with:

```sh
helm upgrade --install dba-toolbox \
  oci://ghcr.io/<owner>/helm-charts/dba-toolbox \
  --version 0.0.3 \
  --namespace dba-toolbox --create-namespace \
  --values connections-values.yaml
```

## Entrypoint Behavior

The entrypoint:

1. Configures all MinIO aliases from the Secret.
2. Reconciles S3 bucket mappings from the Secret.
3. Writes PostgreSQL service and password files from the Secret.
4. Keeps the container running with `sleep infinity`.

The Helm defaults use a non-root UID/GID, RuntimeDefault seccomp, no privilege
escalation, all capabilities dropped, a read-only root filesystem, and default
CPU/memory requests and limits suitable for the Kubernetes Restricted Pod
Security Admission profile.

If any indexed connection is missing a required variable, startup fails and the
missing key is logged.

## Kubernetes database automation

The image includes PostgreSQL 19 clients from Alpine 3.25.1 and the AIStor Client
11.0.0-edge. The build verifies the MinIO binary checksum for each architecture.
The usual MinIO alias configuration, bucket mapping file, and system CA store
also apply to the backup command.

Enable automation in Helm and list the credential Secrets the toolbox may read
in each database namespace.

```yaml
automation:
  enabled: true
  namespaces:
    databases:
      secrets:
        - source-pguser-source
        - target-app
        - target-postgres
```

The toolbox ServiceAccount can list Crunchy and CNPG cluster resources in those
namespaces and read the named Secrets. Use an interactive toolbox shell to pick
a cluster and database, or pass the flags for unattended execution. By default,
the utilities look in the toolbox namespace. Use `--namespace` for a shared
database namespace or `--source-namespace` and `--target-namespace` when they
differ. The commands display a preview and require confirmation or `--apply`.
Kubernetes grants access to credentials. The selected database login determines
what the command may do in PostgreSQL.

The image also includes the official `kubectl cnpg` plugin, pinned to 1.31.0.
With automation enabled, the configured namespace Roles allow CNPG status,
switchover, and backup requests. `cnpg destroy` and other PVC or Secret
destructive operations are not granted. The entrypoint configures the mounted
ServiceAccount token for both the toolbox and `kubectl cnpg` commands. Set
`cnpgPlugin: false` under a namespace to omit the plugin-specific permissions.
Set `pitrRestore: true` to allow creation of a new CNPG or Crunchy cluster
resource for operator-native point-in-time recovery; this does not grant delete
or update access to existing cluster resources.

All four routes use the same migration engine.

- `crunchy_to_crunchy`
- `crunchy_to_cnpg`
- `cnpg_to_cnpg`
- `cnpg_to_crunchy`

For example, preview a move from `public` on Crunchy into `orders` on CNPG.

```sh
crunchy_to_cnpg --namespace databases \
  --source-cluster source --source-database source \
  --target-cluster target --target-secret target-postgres --target-database app \
  --source-schema public --target-schema orders --owner app
```

Migrations take a full logical database dump. This carries all non-system
application schemas, tables and data, sequences, views, indexes, constraints,
triggers, types, and non-extension functions, procedures, and aggregates.
Before restore, the utility compares the source routine count with routine
entries in the archive and stops if they do not match. Large objects are included
in this full-database path.

For schema remapping, provide both `--source-schema` and `--target-schema`.
The utility renames that schema in a clean staging database, while preserving
the other application schemas and their dependencies in the full dump. A
source-schema by itself is rejected because schema-filtered dumps can omit
cross-schema dependencies. For an in-database table move, use `migrate_schema`.
The destination schema name must be unused.

Every migration runs a read-only preflight before dumping and refuses to merge
into a populated target database. Missing or mismatched extensions, older target
PostgreSQL, unavailable procedural languages, foreign tables, replication
publications/subscriptions, unhandled security labels, non-superuser event
triggers, and native C routines stop the operation before the target is changed.
For schema remapping, `--extensions` must list every non-`plpgsql` extension in
the source, installed at the same version and schema on the target; the utility
recreates these in its staging database. Extension-owned objects and their
configuration data are intentionally excluded, so custom edits to extension
member functions are not carried. Review the extension package and its data
separately.

The restore runs in a single transaction, so a PostgreSQL restore error rolls
back rather than leaving a partially populated target. The preflight calls out
database settings, roles, ACLs, tablespace placement, and replication settings
that are intentionally not copied; those need an explicit target-side plan.
Schema remapping stops for SQL/PLpgSQL routines with textual bodies because
PostgreSQL cannot reliably rewrite names embedded in routine text. Configure
applications to use qualified names after a schema rename. The toolbox leaves
configured search paths at their existing defaults.

For either operator, `migrate_schema` moves tables inside one database. Use
`--tables '*'` for all application tables in the source schema. The command
moves PostgreSQL-owned indexes and sequences with their tables and supports
`--owner` for transferring table ownership.

For a whole-schema move across databases, supply the `--target-operator`,
`--target-cluster`, and `--target-database` flags along with both schema names.

```sh
migrate_schema --namespace databases --source-operator cnpg \
  --source-cluster target --source-database app \
  --source-schema public --target-schema orders --tables order_items,customers
```

`deleting_role` requires a successor owner and a database administrator Secret
with access to the affected databases. It protects operator-managed roles.
Ownership and grant cleanup commits per database, so a failed run reports the
database where it stopped and leaves the role in place.

```sh
deleting_role --namespace databases --source-operator cnpg \
  --source-cluster target --source-secret target-postgres --source-database postgres \
  --role retired_app --owner app
```

`backup` uses a regular PostgreSQL custom-format dump and the configured bucket
for the selected MinIO alias. Specify `--bucket` to override the mapping. The
utility verifies the uploaded archive by reading it back and comparing SHA-256,
then uploads a checksum file and reports the local backup path.

Full backups preserve extension definitions and configuration data. A restore
environment needs the source extensions and any required preload settings, such
as `pgaudit` in `shared_preload_libraries`.

```sh
backup --namespace databases --source-operator crunchy \
  --source-cluster source --source-database source --alias primary-s3 --apply
```

### Restore, preflight, verification, inventory, and maintenance

`list_backups` lists logical dump archives under the configured alias, bucket,
and prefix, newest first. `restore_backup` uses the same listing and prompts you
to choose an archive when `--backup-object` is omitted. You can scope the list
with `--alias`, `--bucket`, and `--prefix`; no manual download is needed. For
unattended use, pass `--backup-object alias/bucket/path.dump` explicitly.

Restore downloads the custom-format dump directly from S3 inside the utility
and restores it into a **new database**. The target credential needs
`CREATEDB`. Existing databases are never replaced. `--test-restore` creates a
temporary database, restores and checks it, then drops that temporary database.

```sh
restore_backup --target-operator cnpg --target-cluster target \
  --target-secret target-postgres --backup-object primary-s3/backups/app.dump \
  --database-name app_restored --apply

restore_backup --target-operator cnpg --target-cluster target \
  --target-secret target-postgres --backup-object primary-s3/backups/app.dump \
  --test-restore --apply

list_backups --alias primary-s3 --prefix postgres

# Interactive: lists backups, then prompts for the archive and new database name.
restore_backup --target-operator cnpg --target-cluster target \
  --target-secret target-postgres --database-name app_restored --apply
```

`migration_preflight` runs the same safety checks used automatically by every
database migration. It inventories routine kinds/languages, extensions, large
objects, foreign tables, replication configuration, event triggers, security
labels, source owners, target contents, templates, and database settings. It is
read-only; blockers must be resolved before migration.

```sh
migration_preflight --source-operator crunchy --source-cluster source \
  --source-database app --target-operator cnpg --target-cluster target \
  --target-database app --source-schema public --target-schema orders
```

`migration_verify` checks application table row counts, column shapes, table
owners, and extension inventories. Run it while writes are paused if you need a
meaningful row-count comparison.

```sh
migration_verify --source-operator crunchy --source-cluster source \
  --source-database app --target-operator cnpg --target-cluster target \
  --target-database app --source-schema public --target-schema orders \
  --owner app
```

`database_inventory` lists database owners and sizes, application schemas,
installed extensions, and login/privilege attributes for roles. `database_health`
reports connection counts, long-running work, blocked sessions, replication
status, and vacuum/analyze statistics. These commands are read-only.

```sh
database_inventory --source-operator cnpg --source-cluster target \
  --source-secret target-postgres --source-database postgres

database_health --source-operator crunchy --source-cluster source \
  --source-secret source-admin --source-database postgres
```

`drop_database` refuses to remove the current, template, or `postgres`
database. It refuses active connections unless `--terminate-sessions` is
provided, then still requires `--apply` or interactive confirmation.

```sh
drop_database --source-operator cnpg --source-cluster target \
  --source-secret target-postgres --source-database postgres \
  --database-name retired_app --apply
```

`pitr_restore` creates a **new cluster** using the source operator's physical
base-backup and WAL archive configuration. The logical dumps produced by
`backup` are not PITR archives. The source must have a usable physical backup
before the requested timestamp and all WAL through the target time. CNPG native
Barman storage and the CNPG Barman Cloud plugin are supported; Crunchy uses the
selected pgBackRest repository. It prints the generated resource before asking
for confirmation.

```sh
pitr_restore --source-operator cnpg --source-cluster orders-db \
  --restore-cluster orders-db-recovery \
  --target-time 2026-12-13T14:30:00Z --apply

pitr_restore --source-operator crunchy --source-cluster orders-db \
  --restore-cluster orders-db-recovery --repo repo1 \
  --target-time 2026-12-13T14:30:00Z --apply
```

PITR creation requires this additional, namespace-scoped permission:

```yaml
automation:
  enabled: true
  namespaces:
    databases:
      pitrRestore: true
      secrets:
        - orders-db-backup
        - orders-db-pguser-app
```
