# ---- build: a single static binary, standard library only ----
FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod *.go page.html ./
COPY assets ./assets
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /webprint .

# ---- run: same CUPS client + LibreOffice as the Python image, no Python ----
# poppler-utils draws the page preview; cups-bsd (lpq) is a fallback for the queue view
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
      cups-client cups-bsd poppler-utils libreoffice-core libreoffice-writer \
      fonts-liberation fonts-dejavu-core \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /webprint /usr/local/bin/webprint

# CUPS lets only a job's owner cancel it, and over the shared socket it checks
# the owner by user name and number. For the Cancel button to work, build with
# the name and number of a user that exists on the host (see docker-compose.yml).
# Make one just for this: a host user in the lpadmin group would hand this
# container control of the host's CUPS.
ARG APP_USER=appuser
ARG APP_UID=1000
RUN useradd -m -u ${APP_UID} ${APP_USER} && mkdir /data && chown ${APP_USER} /data
USER ${APP_USER}

ENV LISTEN_ADDR=0.0.0.0:40523 AUDIT_LOG=/data/audit.log HISTORY_FILE=/data/history.json SESSION_FILE=/data/sessions.json
EXPOSE 40523

# Healthy = the web server answers AND CUPS answers through the mounted socket.
# There is no curl in the image, so the binary checks itself. See the reason with:
#   docker inspect --format '{{json .State.Health}}' <container>
HEALTHCHECK --interval=30s --timeout=10s --start-period=20s --retries=3 \
  CMD ["webprint", "-healthcheck"]

CMD ["webprint"]
