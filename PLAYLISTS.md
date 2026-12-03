# Saved playlists

Serve `playlists/` alongside `music/`, `meta/`, and `player/`. The file picker
lists the titles from `playlists/meta.json`. Each listed subfolder has its own
`meta.json` with the same structure. Folder names and filenames in an index are
relative to that index and use their original spelling.

```json
{
  "folders": ["Live sets"],
  "playlists": [
    {"file": "morning.json", "title": "Morning music"}
  ]
}
```

Each playlist file contains a `tracks` array in the same format as the browser's
saved playlist and an optional plain-text `notes` string. Use `"tags": {}` for
tracks without tags. Track URLs use URL-encoded paths relative to the player.

```json
{
  "title": "Morning music",
  "notes": "Start with headphones.\nThe second side is quieter.",
  "tracks": [
    {
      "name": "01 Opening.mp3",
      "tags": {"artist": "Example Artist", "album": "Example Album", "tracknumber": "1"},
      "url": "../music/Example%20Album/01%20Opening.mp3"
    }
  ]
}
```

To generate the indexes and copy the playlist files, run this from the repository root:

```sh
uv run --project scanner scanner/scan.py --playlists path/to/source-playlists build/playlists
```

The scanner uses each playlist's `title`, falling back to the filename stem.
Pass the same directory twice to refresh the indexes in place. The scanner
skips `meta.json` as input and leaves playlist files untouched when refreshing
in place. Changes to a playlist's contents update the `last_updated` timestamp
on its index and ancestor indexes. Upload the generated indexes with the
playlist files so Sonos can pick up the changes automatically.

Use the `+` beside a saved playlist to append its tracks in order. The Tags pane
shows the saved playlist's notes when one of those tracks is selected.
