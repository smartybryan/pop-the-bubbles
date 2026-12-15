# Deploying Pop! on oyd

The zip has everything the server needs. The game's pages, scripts, icons and
a starter set of voice clips are built into the `pop-the-bubbles` binary.

## First install

From the repo, on your Mac:

```sh
make deploy
```

That builds the Linux binary, copies the zip to `bryan@oyd:/home/bryan/pop-the-bubbles`,
unzips it and runs `deploy.sh`. The first time, `deploy.sh` will stop because
there's no password yet. On oyd:

```sh
cd ~/pop-the-bubbles
cp pop-the-bubbles.env.example pop-the-bubbles.env && chmod 600 pop-the-bubbles.env
nano pop-the-bubbles.env      # set POP_PASSWORD
./deploy.sh
```

The server listens on `127.0.0.1:8082`. On its first start it creates
`data/voice/` and copies in the clips that were built into the binary, so the
game has its recorded voice from the start.

## HTTPS in front of it

The recording page needs HTTPS: browsers only allow the microphone on secure
pages, and the sign-in cookie is marked secure. Set it up the same way as
puzzle-table and christmas-duck, with a subdomain pointed at `127.0.0.1:8082`.
Pass `X-Forwarded-Proto: https`, and allow request bodies of at least 64 MB
(sending every clip at once is about 2 MB, so the default is usually fine).

On cPanel / WHM (Apache) instead, replacing `USER` and `pop.example.com`:

```sh
sudo mkdir -p /etc/apache2/conf.d/userdata/ssl/2_4/USER/pop.example.com
sudo tee /etc/apache2/conf.d/userdata/ssl/2_4/USER/pop.example.com/pop-the-bubbles.conf <<'EOF'
ProxyPreserveHost On
ProxyPass        / http://127.0.0.1:8082/
ProxyPassReverse / http://127.0.0.1:8082/
RequestHeader set X-Forwarded-Proto "https"
EOF
sudo /scripts/rebuildhttpdconf && sudo /scripts/restartsrv_httpd
```

Caddy (what oyd uses), added to `/etc/caddy/Caddyfile`:

```
bubbles.oldyellowdoor.com {
	reverse_proxy 127.0.0.1:8082
}
```

Then `sudo caddy validate --config /etc/caddy/Caddyfile && sudo systemctl reload caddy`.
Caddy fetches the certificate itself once the name resolves to oyd, and
passes `X-Forwarded-Proto` and `X-Forwarded-For` on its own.

## Upgrading

`make deploy` again. The clips in `data/` are kept: the built-in clips only
fill an empty data folder.

## Backups and logs

- Back up `~/pop-the-bubbles/data`. It holds every recording (`data/voice/`)
  and `secret.key` (losing that only signs every device out).
- Output goes to `~/pop-the-bubbles/pop-the-bubbles.log`.

To pull the recordings back into the repo, so the next build seeds a fresh
install with them:

```sh
rsync -a --exclude '.tmp-*' bryan@oyd:pop-the-bubbles/data/voice/ voice/
```
