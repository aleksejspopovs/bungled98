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
