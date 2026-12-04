package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
)

const (
	maxDocumentSize   = 32 << 20
	rootMusicIndex    = "meta/meta.json"
	rootPlaylistIndex = "playlists/meta.json"
	artworkTokenParam = "sonos_art"
)

var errNotFound = errors.New("item not found")

type itemKind byte

const (
	rootKind itemKind = iota
	musicFolder
	playlistFolder
	playlist
	track
)

type item struct {
	id, title, path string
	kind            itemKind
	tags            map[string]string
	cover           json.RawMessage
}

var (
	root      = item{id: "root", title: "bungled98", kind: rootKind}
	music     = item{id: "music", title: "Music", kind: musicFolder}
	playlists = item{id: "playlists", title: "Playlists", kind: playlistFolder}
)

type trackFile struct {
	Name       string
	Tags       map[string]string
	URL        string
	Cover      json.RawMessage `json:"cover,omitempty"`
	DurationMS *int64          `json:"duration_ms,omitempty"`
}

type playlistEntry struct {
	File  string
	Title string
}

type document struct {
	Folders     []string
	Songs       []trackFile
	Playlists   []playlistEntry
	Tracks      []trackFile
	Total       *int
	Cover       json.RawMessage `json:"cover,omitempty"`
	LastUpdated string          `json:"last_updated,omitempty"`
}

type upstreamConfig struct {
	base           url.URL
	user, password string
	artworkToken   string
}

type catalog struct {
	upstream        upstreamConfig
	client          *http.Client
	musicVersion    string
	playlistVersion string
	mu              sync.Mutex
	documents       map[string]*documentLoad
}

type documentLoad struct {
	done chan struct{}
	doc  document
	err  error
}

func newCatalog(upstream upstreamConfig, client *http.Client) *catalog {
	return &catalog{
		upstream: upstream, client: client,
		documents: make(map[string]*documentLoad),
	}
}

func (c *catalog) version() string {
	if c.musicVersion == "" {
		return c.playlistVersion
	}
	if c.playlistVersion == "" {
		return c.musicVersion
	}
	return c.musicVersion + ":" + c.playlistVersion
}

// cacheDocument seeds a new catalog before it is shared with request handlers.
func (c *catalog) cacheDocument(file string, doc document) {
	loaded := &documentLoad{done: make(chan struct{}), doc: doc}
	close(loaded.done)
	c.documents[file] = loaded
}

func (c *catalog) load(ctx context.Context, file string) (document, error) {
	c.mu.Lock()
	pending := c.documents[file]
	if pending == nil {
		pending = &documentLoad{done: make(chan struct{})}
		c.documents[file] = pending
		// A canceled caller should not cancel the shared fetch.
		go func() {
			pending.doc, pending.err = c.fetch(file)
			c.mu.Lock()
			defer c.mu.Unlock()
			if pending.err != nil {
				delete(c.documents, file)
			}
			close(pending.done)
		}()
	}
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		return document{}, ctx.Err()
	case <-pending.done:
		return pending.doc, pending.err
	}
}

func (c *catalog) fetch(file string) (document, error) {
	var doc document
	u := c.upstream.base
	u.Path = "/" + file
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return doc, err
	}
	req.SetBasicAuth(c.upstream.user, c.upstream.password)
	resp, err := c.client.Do(req)
	if err != nil {
		return doc, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		// The scanner omits the music index for empty catalogs. Playlists
		// are optional on older deployments.
		switch file {
		case rootMusicIndex:
			return document{Folders: []string{}, Songs: []trackFile{}}, nil
		case rootPlaylistIndex:
			return document{Folders: []string{}, Playlists: []playlistEntry{}}, nil
		default:
			return doc, errNotFound
		}
	}
	if resp.StatusCode != http.StatusOK {
		return doc, fmt.Errorf("%s returned HTTP %d", file, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentSize+1))
	if err != nil {
		return doc, err
	}
	if len(data) > maxDocumentSize {
		return doc, fmt.Errorf("%s exceeds metadata size limit", file)
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return doc, fmt.Errorf("%s: %w", file, err)
	}
	switch {
	case strings.HasPrefix(file, "meta/") && doc.Folders != nil && doc.Songs != nil:
	case path.Base(file) == "meta.json" && doc.Folders != nil && doc.Playlists != nil:
	case path.Base(file) != "meta.json" && doc.Tracks != nil:
	default:
		return doc, fmt.Errorf("%s has an invalid document structure", file)
	}
	return doc, nil
}

func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00") && !strings.ContainsAny(s, "\r\n")
}

func (i item) musicIndex() string {
	return path.Join("meta", i.path, "meta.json")
}

func (c *catalog) children(ctx context.Context, parent item) ([]item, *int, error) {
	if parent.kind == rootKind {
		return []item{playlists, music}, nil, nil
	}
	if parent.kind == track {
		return nil, nil, errNotFound
	}

	file := parent.path
	switch parent.kind {
	case musicFolder:
		file = parent.musicIndex()
	case playlistFolder:
		file = path.Join("playlists", file, "meta.json")
	case playlist:
		file = path.Join("playlists", file)
	}
	doc, err := c.load(ctx, file)
	if err != nil {
		return nil, nil, err
	}
	items := make([]item, 0, len(doc.Folders)+len(doc.Songs)+len(doc.Playlists)+len(doc.Tracks))
	for _, folder := range doc.Folders {
		if !validSegment(folder) {
			return nil, nil, fmt.Errorf("%s contains an invalid folder name", file)
		}
		items = append(items, parent.child(parent.kind, path.Join(parent.path, folder), folder, nil))
	}
	for _, song := range doc.Songs {
		if !validSegment(song.Name) {
			return nil, nil, fmt.Errorf("%s contains an invalid track name", file)
		}
		child := parent.child(track, path.Join(parent.path, song.Name), song.Name, song.Tags)
		child.cover = song.Cover
		items = append(items, child)
	}
	for _, entry := range doc.Playlists {
		if !validSegment(entry.File) || entry.File == "meta.json" || strings.TrimSpace(entry.Title) == "" {
			return nil, nil, fmt.Errorf("%s contains an invalid playlist entry", file)
		}
		items = append(items, parent.child(playlist, path.Join(parent.path, entry.File), entry.Title, nil))
	}
	for _, song := range doc.Tracks {
		mediaPath, ok := playlistTrackPath(song.URL)
		if !ok || song.Name == "" {
			return nil, nil, fmt.Errorf("%s contains an invalid playlist track", file)
		}
		child := parent.child(track, mediaPath, song.Name, song.Tags)
		child.cover = song.Cover
		items = append(items, child)
	}
	return items, doc.Total, nil
}

func playlistTrackPath(raw string) (string, bool) {
	relative, ok := strings.CutPrefix(raw, "../music/")
	if !ok || strings.ContainsAny(relative, "?#") {
		return "", false
	}
	return decodeTrackPath(relative)
}

func decodeTrackPath(relative string) (string, bool) {
	segments := strings.Split(relative, "/")
	for i, segment := range segments {
		decoded, err := url.PathUnescape(segment)
		if err != nil || !validSegment(decoded) {
			return "", false
		}
		segments[i] = decoded
	}
	return strings.Join(segments, "/"), true
}

func (c *catalog) mediaURL(song item) string {
	u := c.upstream.base
	u.Path = "/music/" + song.path
	return u.String()
}

func (c *catalog) coverURL(folder string, reference json.RawMessage) string {
	var cover []string
	if c.upstream.artworkToken == "" || len(reference) == 0 || json.Unmarshal(reference, &cover) != nil || len(cover) != 2 {
		return ""
	}
	tree, file := cover[0], cover[1]
	if tree != "music" && tree != "meta" || !validSegment(path.Base(file)) {
		return ""
	}
	for _, segment := range strings.Split(file, "/") {
		if segment != ".." && !validSegment(segment) {
			return ""
		}
	}
	relative := path.Join(folder, file)
	if relative == ".." || strings.HasPrefix(relative, "../") {
		return ""
	}

	u := c.upstream.base
	u.Path = "/" + path.Join(tree, relative)
	u.RawPath = ""
	query := u.Query()
	query.Set(artworkTokenParam, c.upstream.artworkToken)
	u.RawQuery = query.Encode()
	return u.String()
}

const (
	// Ten routing components plus one leaf hash fit within the 128-character SMAPI limit.
	componentSize   = 8
	routePrefixSize = 10 * componentSize
	maxRouteSize    = routePrefixSize + componentSize
)

func (parent item) child(kind itemKind, file, title string, tags map[string]string) item {
	var branch byte
	var route []byte
	switch parent.id {
	case "music":
		branch = 'm'
	case "playlists":
		branch = 'p'
	default:
		branch = parent.id[0]
		route, _ = base64.RawURLEncoding.DecodeString(parent.id[2:])
	}

	// Each component selects a child from its parent's index. Include the
	// kind to distinguish collections from tracks with the same path.
	digest := sha256.Sum256(append([]byte{byte(kind)}, file...))
	prefix := string(branch) + "."
	if len(route) == maxRouteSize {
		// Deep paths retain a routable prefix. Fold the remaining path
		// into the last hash and resolve it within that subtree.
		digest = sha256.Sum256(append(route[routePrefixSize:], digest[:]...))
		route = route[:routePrefixSize]
		prefix = string(branch) + "~"
	}
	route = append(route, digest[:componentSize]...)
	return item{id: prefix + base64.RawURLEncoding.EncodeToString(route), kind: kind, path: file, title: title, tags: tags}
}

func (c *catalog) resolve(ctx context.Context, id string) (item, error) {
	switch id {
	case "root":
		return root, nil
	case "music":
		return music, nil
	case "playlists":
		return playlists, nil
	}
	if len(id) < 3 || len(id) > 128 || (id[1] != '.' && id[1] != '~') {
		return item{}, errNotFound
	}
	var parent item
	switch id[0] {
	case 'm':
		parent = music
	case 'p':
		parent = playlists
	default:
		return item{}, errNotFound
	}
	route, err := base64.RawURLEncoding.Strict().DecodeString(id[2:])
	if err != nil || len(route) == 0 || len(route) > maxRouteSize || len(route)%componentSize != 0 {
		return item{}, errNotFound
	}
	deep := id[1] == '~'
	if deep && len(route) != maxRouteSize {
		return item{}, errNotFound
	}
	for size := componentSize; size <= len(route); size += componentSize {
		if deep && size > routePrefixSize {
			return c.findDeep(ctx, parent, id)
		}
		nextID := id[:1] + "." + base64.RawURLEncoding.EncodeToString(route[:size])
		children, _, err := c.children(ctx, parent)
		if err != nil {
			return item{}, err
		}
		found := false
		for _, child := range children {
			if child.id == nextID {
				parent, found = child, true
				break
			}
		}
		if !found {
			return item{}, errNotFound
		}
	}
	return parent, nil
}

func (c *catalog) findDeep(ctx context.Context, parent item, id string) (item, error) {
	children, _, err := c.children(ctx, parent)
	if err != nil {
		return item{}, err
	}
	for _, child := range children {
		if child.id == id {
			return child, nil
		}
		if child.kind != track {
			found, err := c.findDeep(ctx, child, id)
			if !errors.Is(err, errNotFound) {
				return found, err
			}
		}
	}
	return item{}, errNotFound
}
