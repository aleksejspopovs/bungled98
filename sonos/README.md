# bungled98 on Sonos

The Go adapter serves SOAP 1.1 SMAPI at `/smapi`. Open **Playlists** for the site's saved playlists or **Music** to browse the directory tree. Saved playlists keep their original track order, including repeats. You can also queue music folders. Playback goes directly to the static host using the Basic Auth header returned to Sonos. Song and album artwork uses the same host with a separate `sonos_art` query token.

## Deploy

Build with Go 1.22 or newer. These commands assume Caddy runs under the standard `caddy` account and group. If your installation uses a different group, set `Group=` in the unit to match.

Create `/etc/bungled98-sonos.env` with `sudoedit` and fill in the static host and its Basic Auth credentials. Give the file mode `0600` with `sudo chmod 0600 /etc/bungled98-sonos.env`.

```ini
BUNGLED98_UPSTREAM_URL=https://music.example.com
BUNGLED98_UPSTREAM_USER=your-user
BUNGLED98_UPSTREAM_PASSWORD=your-password
BUNGLED98_ARTWORK_TOKEN=your-artwork-token

# Optional web playback reporting
# BUNGLED98_PLAYER_REPORT_TOKEN=your-web-reporting-token
# BUNGLED98_PLAYER_ORIGIN=https://player.example.com
```

For artwork, set `BUNGLED98_ARTWORK_TOKEN` to the same hex token as the artwork check in `build/fastly-b98-v9/snippets/recv-basic-auth-check.vcl`. Apply the snippet to the Fastly service and restart the adapter after changing the environment file.

Set `BUNGLED98_PLAYER_REPORT_TOKEN` to enable web reporting. Set `BUNGLED98_PLAYER_ORIGIN` only if the browser player uses a different origin than `BUNGLED98_UPSTREAM_URL`. Use the scheme and hostname with no trailing slash. See the [web playback reporting setup](../README.md#web-playback-reporting).

When running the binary directly, set the same environment variables. The build requires CGO and a C compiler for the bundled SQLite library. If you're updating an existing deployment, restart the service after installing the updated binary and unit and running `sudo systemctl daemon-reload`.

```sh
cd sonos
CGO_ENABLED=1 go build -o /tmp/bungled98-sonos .
sudo useradd --system --no-create-home --shell /usr/sbin/nologin bungled98-sonos
sudo install -m 0755 /tmp/bungled98-sonos /usr/local/bin/bungled98-sonos
sudo install -m 0644 bungled98-sonos.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now bungled98-sonos
```

Set the hostname in the supplied [Caddyfile](Caddyfile) or set `SONOS_HOST` in Caddy's service environment. Point the hostname's public DNS at Caddy and make standard HTTPS available so Caddy can manage TLS.

For a new deployment, generate a 16-byte secret on the Caddy server. If you already have a working 32- or 64-character hex token, keep it. If Caddy uses a different group, substitute it for `caddy`.

```sh
sudo install -o root -g caddy -m 0640 /dev/null /etc/caddy/bungled98-smapi-token
openssl rand -hex 16 | tr -d '\n' | sudo tee /etc/caddy/bungled98-smapi-token >/dev/null
```

Replace the existing site block with the supplied Caddyfile block and reload Caddy. For both IPv4 and IPv6, Caddy requires the secret in the path and proxies requests over the Unix socket. Treat the full URLs as credentials. The SMAPI URL grants access to the upstream playback credentials and artwork token.

In the [Sonos Integration Sandbox](https://docs.sonos.com/docs/test-your-service), register `https://<your-hostname>/smapi/<secret>` as the SMAPI endpoint, using the value from `sudo cat /etc/caddy/bungled98-smapi-token`. Select **Anonymous** authentication and add your Sonos ID. Save the configuration and use **Refresh → Send** to publish it. The adapter exposes a shared, read-only catalog.

For a local SOAP check on the server, use an account with socket access:

```sh
sudo curl --unix-socket /run/bungled98-sonos/smapi.sock \
  -H 'Content-Type: text/xml; charset=utf-8' \
  --data '<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><getMetadata xmlns="http://www.sonos.com/Services/1.1"><id>root</id><index>0</index><count>10</count></getMetadata></s:Body></s:Envelope>' \
  http://localhost/smapi
```

## Refresh the catalog

The adapter fetches both root indexes at startup and every 15 minutes. It uses their `last_updated` timestamps to build the version returned by `getLastUpdate`. A change to either timestamp clears the cached music and playlist documents.

To refresh immediately after uploading metadata or changing playlists, run:

```sh
sudo systemctl reload bungled98-sonos
```

Reload sends `SIGHUP`, fetches both root indexes, and clears the rest of the cache even if the timestamps stay the same. If running the binary directly, send `SIGHUP` to its process.

## Enable playback reporting

1. Run the updated music scanner against the existing music and metadata directories, upload the updated metadata, and reload the adapter. A regular scan backfills `duration_ms` in existing music `meta.json` files. Use `--deep` if you also need to refresh durations for files replaced under the same name.
2. Install the updated binary and systemd unit, then run `sudo systemctl daemon-reload` and `sudo systemctl restart bungled98-sonos`. Apply the updated [Caddyfile](Caddyfile) site block and reload Caddy. Its reporting route uses the existing `/etc/caddy/bungled98-smapi-token` file.
3. Set **Reporting Endpoint** under **Sonos Music API** in the Sonos dashboard to `https://<your-hostname>/report/v2.3/<secret>`. Save and publish the sandbox configuration with **Refresh → Send**. Sonos appends `/timePlayed` to that base URL. See [Sonos reporting setup](https://docs.sonos.com/docs/add-reporting).

The adapter records only `final` reports in the `playback` table at `/var/lib/bungled98-sonos/playback.sqlite3`. For a direct launch, use `-playback-db /path/to/playback.sqlite3` to override the default `playback.sqlite3` in the current directory. SQLite uses WAL with full synchronization and a timestamp index for ordered and range queries.

Each row stores `timestamp_ms` (Unix epoch milliseconds), `path` (relative to `music/`), `duration_played_ms`, `track_duration_ms`, and `source` (`sonos`). The timestamp estimates when playback ended by subtracting the difference between `timeSincePlaybackMillis` and `durationPlayedMillis` from the receipt time, capped at receipt time. Pauses followed by a resume can make this estimate early. Track duration is `NULL` when the catalog has no measured duration. Sonos report IDs, when supplied, make retry inserts idempotent.

## Troubleshoot adding the service

On the server running the adapter and Caddy, follow both journals while retrying in the Sonos app:

```sh
sudo journalctl -f -u caddy -u bungled98-sonos -o short-iso
```

Caddy's `http.log.access.bungled98_sonos` entries show the source IP, method, status, and `request.uri`. The logger replaces exactly 32 lowercase hex characters between two slashes or between a slash and the end of the URI with `[redacted]`. The adapter logs the SOAP operation, status and duration. A `404` on a SOAP POST usually means the URL token differs from the token file or Caddy cannot read the file. A `502` points to the adapter or the Unix socket. After changing the Sandbox settings, allow up to ten minutes for Sonos to publish them.
