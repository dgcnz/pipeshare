# Deploying pipeshare

Setup we use: the server on a VPS behind a Cloudflare Tunnel (HTTPS, no open ports), clients on
laptops and cluster login nodes. Replace `pipeshare.dgcnz.com`, `vps` (SSH host) and `you` (VPS
user) as needed.

## 1. Build and copy the binary

Static binary, no dependencies; works on any Linux (including old-glibc cluster nodes).

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o pipeshare-linux ./cmd/pipeshare   # arm64 VPS: GOARCH=arm64
scp pipeshare-linux vps:/tmp/pipeshare && ssh vps 'sudo install -m 755 /tmp/pipeshare /usr/local/bin/pipeshare'
```

## 2. Run the server with systemd

`/etc/systemd/system/pipeshare.service`:

```ini
[Unit]
Description=pipeshare
After=network-online.target

[Service]
User=you
ExecStart=/usr/local/bin/pipeshare serve --addr 127.0.0.1:8080 --public-url https://pipeshare.dgcnz.com
Restart=always

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload && sudo systemctl enable --now pipeshare
journalctl -u pipeshare -n 20          # prints the open link and the client export line
```

Data lives in `~you/.local/share/pipeshare` (SQLite database, `auth.json`, `assets/`). The server
listens on localhost only; the tunnel is the only way in.

## 3. Cloudflare Tunnel

**Existing locally managed tunnel** (our VPS: `/etc/cloudflared/config.yml`): back up the config,
add an ingress rule above the final `http_status:404` rule, validate, route DNS, restart (the other
hostnames on the tunnel blip for a few seconds):

```yaml
  - hostname: pipeshare.dgcnz.com
    service: http://127.0.0.1:8080
```

```bash
sudo cp -p /etc/cloudflared/config.yml /etc/cloudflared/config.yml.bak-pre-pipeshare
cloudflared tunnel --config /etc/cloudflared/config.yml ingress validate
cloudflared tunnel route dns <tunnel-id> pipeshare.dgcnz.com     # adds the CNAME
sudo systemctl restart cloudflared
```

**New tunnel**: Cloudflare dashboard → Zero Trust → Networks → Tunnels → Create tunnel, run the
`sudo cloudflared service install <token>` it shows, and add the public hostname
`pipeshare.dgcnz.com` → `http://localhost:8080`.

Limits that matter: request bodies ≤ 100 MB on the free plan (pipeshare caps uploads at 95 MiB;
pushes are 4 MiB batches). Live updates (SSE, heartbeat every 15 s) work through the tunnel —
verified 2026-11-17: rows pushed from a laptop appeared in the browser within ~1 s.
Cloudflare rewrites `Cache-Control` on `.js`/`.css` (zone "Browser Cache TTL", 4 h) and caches them
at the edge; pipeshare therefore references UI files with a build hash (`app.js?v=<hash>`), so a
new deploy is picked up immediately.

## 4. Clients

Get the token on the VPS (`journalctl -u pipeshare` or `~you/.config/pipeshare/server.json`), then
on each client machine (laptop, cluster login node):

```bash
export PIPESHARE_URL=https://pipeshare.dgcnz.com PIPESHARE_TOKEN=ps_w_...   # e.g. in ~/.bashrc
pipeshare ls
```

On the cluster, copy the same Linux binary to `~/bin/pipeshare`. Training runs on compute nodes and
writes its log to the shared filesystem; the login node follows it (keep it alive with tmux):

```bash
id=$(pipeshare stream create)
tail -n+1 -F ~/scratch/runs/exp-42/train.log | python parse.py | pipeshare stream push $id
```

If the tail dies (login-node reboot), start it again into a new stream and
`pipeshare stream replace <old> <new>`.

## 5. Backups and upgrades

- Back up `~you/.local/share/pipeshare/` (stop the service, or copy the database with
  `sqlite3 pipeshare.db ".backup backup.db"`).
- Upgrade: build, copy, `sudo systemctl restart pipeshare`. Clients retry while it restarts;
  open dashboards reconnect by themselves.
- Also copy the same binary to client machines (e.g. `scp pipeshare-linux ivi:bin/pipeshare`):
  validation and rendering are server-side, but `pipeshare docs`/`schema`, which agents read, are
  compiled into the client.
