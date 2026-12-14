# Deploying dmsx

## Container

Build the image and start it with the example compose file:

```bash
docker compose -f deploy/docker-compose.yml up -d --build
curl -fsS http://127.0.0.1:8080/api/health
```

The image builds the console from `web/`, embeds the official `gh-ost` release, and installs
`mysqldump`, `pg_dump` / `pg_basebackup`, `mongodump` / `mongorestore` / `mongosh` and `restic`.
The service runs as the unprivileged `dmsx` user with `DMSX_DATA=/var/lib/dmsx`; the named volume
keeps the metadata database and `master.key`. The image exposes a `HEALTHCHECK` that runs
`dmsx healthcheck`.

To build without compose:

```bash
docker build -t dmsx:local .
docker run -d --name dmsx -p 127.0.0.1:8080:8080 -v dmsx-data:/var/lib/dmsx dmsx:local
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
