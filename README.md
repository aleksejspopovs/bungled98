bungled98 is a web-based music player for a single music collection. It is idiosyncratically designed:

* Deploys to a static web host, with player, music files, and metadata stored separately for cheap updates.
  * Player is pure JavaScript, no build step.
* Exposes ID3 tags for display, but primary navigation is by folder structure.
* Minimalistic interface, inspired by foobar2000.

The browser player and its metadata are separate:

* scanner/ scans the collection and dumps information about it into JSON files with the same folder structure.
  * This has two purposes: support static file hosting that does not provide directory listings and support tags without having to read them in the browser.
* player/ reads the metadata and manages playback.

See [PLAYLISTS.md](PLAYLISTS.md) for saved playlists.

See [sonos/README.md](sonos/README.md) to browse and play the same catalog on Sonos.

## Web playback reporting

The web player can report to the same SQLite database as the Sonos adapter. Install the updated adapter and apply its [Caddyfile](sonos/Caddyfile) site block. Set `BUNGLED98_PLAYER_REPORT_TOKEN` in `/etc/bungled98-sonos.env` to a separate token for web reporting. CORS allows the origin of `BUNGLED98_UPSTREAM_URL` by default. If the player runs on another origin, set `BUNGLED98_PLAYER_ORIGIN` to that origin with no trailing slash. Restart the adapter and reload Caddy.

Serve `/config/player.json` from the CDN that serves the player, with the full reporting URL and the matching web token:

```json
{
  "reporting": {
    "url": "https://sonos.example.com/report/web",
    "token": "your-web-reporting-token"
  }
}
```

The browser sends the token in the `Authorization` header. Anyone who can load the config can read this token, so keep it separate from the Sonos secret and upstream credentials. Leave the file absent to disable web reporting in the player.

Stopping, skipping, or reaching the end of a track sends its final position if it reached at least one second. The adapter stores that position as `duration_played_ms`, with the total track duration, receipt time, and `source = 'web'`. Pause and seek actions alone send no report.
