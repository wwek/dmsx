# Deploying dmsx

## Container

Build the image and start it with the example compose file:

```bash
export DMSX_SETUP_TOKEN=$(openssl rand -hex 24)
docker compose -f deploy/docker-compose.yml up -d --build
curl -fsS http://127.0.0.1:8080/api/health
```

A published container port reaches dmsx from the Docker bridge, not loopback, so `/api/setup`
refuses a first-run password unless the request carries the one-time token from
`DMSX_SETUP_TOKEN`. Set the operator password once with:

```bash
curl -fsS -X POST http://127.0.0.1:8080/api/setup \
  -H "Content-Type: application/json" \
  -H "X-DMSX-Setup-Token: $DMSX_SETUP_TOKEN" \
  -d '{"password":"choose-a-password"}'
```

The token only covers that first setup; once a password exists `/api/setup` refuses every
request, and the variable can be removed. Without `DMSX_SETUP_TOKEN`, only a loopback request
can initialize the operator.

The image builds the console from `web/`, embeds the official `gh-ost` release, and installs
`mysqldump`, `pg_dump` / `pg_basebackup`, `mongodump` / `mongorestore` / `mongosh` and `restic`.
Those clients and `restic` come from Debian packages installed with `apt`; the image is built
without `resticembed`, so it uses the packaged restic rather than an embedded copy.
The service runs as the unprivileged `dmsx` user with `DMSX_DATA=/var/lib/dmsx`; the named volume
keeps the metadata database and `master.key`. The image exposes a `HEALTHCHECK` that runs
`dmsx healthcheck`.

To build without compose:

```bash
docker build -t dmsx:local .
docker run -d --name dmsx -p 127.0.0.1:8080:8080 -e DMSX_SETUP_TOKEN="$DMSX_SETUP_TOKEN" \
  -v dmsx-data:/var/lib/dmsx dmsx:local
docker exec dmsx dmsx healthcheck
```

## systemd user service

The committed unit is `deploy/dmsx.service`. It runs as an unprivileged user unit, keeps data in
`~/.local/share/dmsx`, listens on `127.0.0.1:8080`, and reads optional settings from
`~/.config/dmsx/dmsx.env`. Do not enable it before you have reviewed the paths and the data
directory.

```bash
install -Dm0755 dmsx ~/.local/bin/dmsx
mkdir -p ~/.config/systemd/user
cp deploy/dmsx.service ~/.config/systemd/user/dmsx.service
systemctl --user daemon-reload
systemctl --user start dmsx
dmsx healthcheck
systemctl --user status dmsx
```

Stop it with `systemctl --user stop dmsx`. To keep it running after logout, enable lingering for
that user (`loginctl enable-linger <user>`) and only then enable the unit with
`systemctl --user enable dmsx`.
