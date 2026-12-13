ARG ALPINE_VERSION=3.25.0
ARG CNPG_PLUGIN_VERSION=1.31.0

FROM alpine:${ALPINE_VERSION} AS builder

RUN apk add --no-cache go
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
RUN CGO_ENABLED=0 go test ./... \
    && CGO_ENABLED=0 go build -trimpath -o /out/dba-toolbox ./cmd/dba-toolbox

FROM alpine:${ALPINE_VERSION}

ARG CNPG_PLUGIN_VERSION

ENV HOME=/home/backup \
    MC_CONFIG_DIR=/work/.mc \
    PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

RUN apk upgrade --no-cache \
    && apk add --no-cache \
      bash \
      ca-certificates \
      coreutils \
      kubectl \
      postgresql-client \
      tar \
      tzdata \
    && apk add --no-cache --virtual .mc-download curl \
    && case "$(apk --print-arch)" in \
         x86_64) mc_arch=amd64; mc_sha256=9070424613153b75127e166b23ca24974a5fd3752315f3b1ae5b81e51ac3ea20; cnpg_arch=x86_64; cnpg_sha256=b2da505c3d06dc0bf6149fa69bc20aca96ec4ad2c6a8c53bbc7c0ba110ce3fe3 ;; \
         aarch64) mc_arch=arm64; mc_sha256=b04077483eb2c60019b1aae8f7c7fdca153be1fb3fc0a467e6c14c4cf7af5585; cnpg_arch=arm64; cnpg_sha256=c84e4dfe7b2b36a6444920ab6d7c14a6da96ebd3c274c92593bbb5dcdab68f49 ;; \
         *) printf 'Unsupported AIStor Client architecture: %s\n' "$(apk --print-arch)" >&2; exit 1 ;; \
       esac \
    && curl --fail --silent --show-error --location --retry 3 \
      "https://dl.min.io/products/ac/edge/11.0.0-edge/linux-${mc_arch}/mc" --output /tmp/mc \
    && printf '%s  /tmp/mc\n' "$mc_sha256" | sha256sum -c - \
    && install -m 0755 /tmp/mc /usr/local/bin/mc \
    && rm /tmp/mc \
    && curl --fail --silent --show-error --location --retry 3 \
      "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v${CNPG_PLUGIN_VERSION}/kubectl-cnpg_${CNPG_PLUGIN_VERSION}_linux_${cnpg_arch}.tar.gz" --output /tmp/kubectl-cnpg.tar.gz \
    && printf '%s  /tmp/kubectl-cnpg.tar.gz\n' "$cnpg_sha256" | sha256sum -c - \
    && tar -xzf /tmp/kubectl-cnpg.tar.gz -C /tmp kubectl-cnpg \
    && install -m 0755 /tmp/kubectl-cnpg /usr/local/bin/kubectl-cnpg \
    && rm /tmp/kubectl-cnpg /tmp/kubectl-cnpg.tar.gz \
    && apk del .mc-download \
    && addgroup -S -g 65532 backup \
    && adduser -S -D -H -u 65532 -G backup -h /home/backup -s /sbin/nologin backup \
    && mkdir -p /work /home/backup /etc/dba-toolbox/ca-sources /usr/local/share/ca-certificates \
    && chown -R backup:backup /work /home/backup /etc/dba-toolbox \
    && chown backup:backup /usr/local/share/ca-certificates \
    && chmod u+rwx /usr/local/share/ca-certificates \
    && ln -s mc /usr/local/bin/mcli \
    && update-ca-certificates \
    && chown -R backup:backup /etc/ssl/certs \
    && chmod -R u+rwX /etc/ssl/certs

COPY scripts/toolbox-entrypoint.sh /usr/local/bin/toolbox-entrypoint.sh
COPY scripts/kubectl-wrapper.sh /usr/local/bin/kubectl
COPY --from=builder /out/dba-toolbox /usr/local/bin/dba-toolbox

RUN chmod 0755 /usr/local/bin/toolbox-entrypoint.sh /usr/local/bin/kubectl \
    && for utility in crunchy_to_cnpg cnpg_to_cnpg crunchy_to_crunchy cnpg_to_crunchy migrate_schema deleting_role backup list_backups restore_backup migration_preflight migration_verify database_inventory database_health drop_database pitr_restore; do \
      ln -s dba-toolbox "/usr/local/bin/$utility"; \
    done

USER backup
WORKDIR /work

CMD ["/usr/local/bin/toolbox-entrypoint.sh"]
