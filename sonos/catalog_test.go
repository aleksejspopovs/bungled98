package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
)

type catalogTransport func(*http.Request) (*http.Response, error)

const (
	testUpstreamUser     = "test/user@example"
	testUpstreamPassword = "test:password#%&"
	testArtworkToken     = "test-artwork-token"
)

func (fn catalogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func testCatalog(t *testing.T, documents map[string]string, hits map[string]int) *catalog {
	t.Helper()
	var mu sync.Mutex
	client := &http.Client{Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		file := req.URL.Path
		mu.Lock()
		hits[file]++
		mu.Unlock()
		user, password, _ := req.BasicAuth()
		if user != testUpstreamUser || password != testUpstreamPassword {
			return nil, fmt.Errorf("missing upstream authentication")
		}
		body, ok := documents[file]
		status := http.StatusOK
		if !ok {
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return newCatalog(upstreamConfig{
		base:         url.URL{Scheme: "https", Host: "example.test"},
		user:         testUpstreamUser,
		password:     testUpstreamPassword,
		artworkToken: testArtworkToken,
	}, client)
}

func TestDeepTrackIDResolvesWithEmptyCache(t *testing.T) {
	ctx := context.Background()
	documents := make(map[string]string)
	folder := "/meta"
	for i := 0; i < 13; i++ {
		name := fmt.Sprintf("Folder %d — %s", i, strings.Repeat("ā", 22))
		documents[path.Join(folder, "meta.json")] = fmt.Sprintf(`{"folders":[%q],"songs":[],"total":1}`, name)
		folder = path.Join(folder, name)
	}
	filename := "01 #100% & Take.flac"
	documents[path.Join(folder, "meta.json")] = fmt.Sprintf(`{"folders":[],"songs":[{"name":%q}],"total":1}`, filename)
	c := testCatalog(t, documents, make(map[string]int))
	page, err := c.browse(ctx, music, 0, 1, true)
	if err != nil || page.Count != 1 || page.Total != 1 {
		t.Fatalf("recursive browse got %+v, %v", page, err)
	}
	id := page.Items[0].Track.ID
	if len(id) > 128 {
		t.Fatalf("ID exceeds SMAPI limit: %d", len(id))
	}
	s := &service{}
	s.catalog.Store(testCatalog(t, documents, make(map[string]int)))
	body := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><getMediaURI xmlns="http://www.sonos.com/Services/1.1"><id>` + id + `</id></getMediaURI></s:Body></s:Envelope>`
	w := httptest.NewRecorder()
	s.serveSMAPI(w, httptest.NewRequest(http.MethodPost, "/smapi", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("getMediaURI returned HTTP %d: %s", w.Code, w.Body.String())
	}
	var response struct {
		Media struct {
			URI     string       `xml:"getMediaURIResult"`
			Headers []httpHeader `xml:"httpHeaders>httpHeader"`
		} `xml:"Body>getMediaURIResponse"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	uri, err := url.Parse(response.Media.URI)
	if err != nil {
		t.Fatal(err)
	}
	wantPath := path.Join("/music", strings.TrimPrefix(folder, "/meta/"), filename)
	if uri.Scheme != "https" || uri.Host != "example.test" || uri.Path != wantPath || uri.Fragment != "" || uri.User != nil {
		t.Fatalf("incorrect playback URI: %q", uri.Redacted())
	}
	want := httptest.NewRequest(http.MethodGet, "/", nil)
	want.SetBasicAuth(testUpstreamUser, testUpstreamPassword)
	headers := response.Media.Headers
	if len(headers) != 1 || headers[0].Name != "Authorization" || headers[0].Value != want.Header.Get("Authorization") {
		t.Fatal("getMediaURI did not return the expected Basic Authorization header")
	}
}

func TestPlaylistPaginationAndCachePurge(t *testing.T) {
	ctx := context.Background()
	entry := trackFile{Name: "Track & #.mp3", Tags: map[string]string{"title": "Original"}, URL: "../music/Folder/Track%20%26%20%23.mp3"}
	data, err := json.Marshal(document{Tracks: []trackFile{entry, entry}})
	if err != nil {
		t.Fatal(err)
	}
	const file = "/playlists/Set/mix.json"
	documents := map[string]string{
		"/meta/meta.json":          `{"folders":[],"songs":[],"last_updated":"100"}`,
		"/playlists/meta.json":     `{"folders":["Set"],"playlists":[],"last_updated":"200"}`,
		"/playlists/Set/meta.json": `{"folders":[],"playlists":[{"file":"mix.json","title":"Mix"}]}`,
		file:                       string(data),
	}
	hits := make(map[string]int)
	s := &service{}
	s.catalog.Store(testCatalog(t, documents, hits))
	if err := s.refreshCatalog(false); err != nil {
		t.Fatal(err)
	}
	c := s.catalog.Load()
	folder := playlists.child(playlistFolder, "Set", "Set", nil)
	mix := folder.child(playlist, "Set/mix.json", "Mix", nil)
	page, err := c.browse(ctx, mix, 1, 10, false)
	if err != nil || page.Index != 1 || page.Count != 1 || page.Total != 2 {
		t.Fatalf("playlist browse got %+v, %v", page, err)
	}
	id := page.Items[0].Track.ID
	documents[file] = strings.ReplaceAll(documents[file], "Original", "Updated")
	if err := s.refreshCatalog(false); err != nil {
		t.Fatal(err)
	}
	if s.catalog.Load() != c || hits["/meta/meta.json"] != 2 || hits["/playlists/meta.json"] != 2 {
		t.Fatal("unchanged polling should refetch both roots and retain the cache")
	}
	item, err := c.resolve(ctx, id)
	if err != nil || item.tags["title"] != "Original" || hits[file] != 1 {
		t.Fatalf("cached lookup got %+v, %v, %d fetches", item, err, hits[file])
	}
	if err := s.refreshCatalog(true); err != nil {
		t.Fatal(err)
	}
	fresh := s.catalog.Load()
	item, err = fresh.resolve(ctx, id)
	if err != nil || item.tags["title"] != "Updated" || hits[file] != 2 || c.version() != fresh.version() {
		t.Fatalf("purged lookup got %+v, %v, %d fetches", item, err, hits[file])
	}

	documents[file] = strings.ReplaceAll(documents[file], "Updated", "Changed again")
	documents["/playlists/meta.json"] = strings.ReplaceAll(documents["/playlists/meta.json"], "200", "201")
	if err := s.refreshCatalog(false); err != nil {
		t.Fatal(err)
	}
	fresh = s.catalog.Load()
	item, err = fresh.resolve(ctx, id)
	if err != nil || item.tags["title"] != "Changed again" || hits[file] != 3 {
		t.Fatalf("playlist timestamp refresh got %+v, %v, %d fetches", item, err, hits[file])
	}

	body := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><getLastUpdate xmlns="http://www.sonos.com/Services/1.1"/></s:Body></s:Envelope>`
	checkVersion := func(want string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.serveSMAPI(w, httptest.NewRequest(http.MethodPost, "/smapi", strings.NewReader(body)))
		var response struct {
			Update lastUpdate `xml:"Body>getLastUpdateResponse>getLastUpdateResult"`
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusOK || response.Update != (lastUpdate{Catalog: want, Favorites: want}) {
			t.Fatalf("getLastUpdate returned HTTP %d and %+v, want version %q", w.Code, response.Update, want)
		}
	}
	checkVersion("100:201")

	documents["/meta/meta.json"] = strings.ReplaceAll(documents["/meta/meta.json"], "100", "101")
	documents["/playlists/meta.json"] = "invalid JSON"
	if err := s.refreshCatalog(false); err == nil {
		t.Fatal("expected an error fetching the invalid playlist index")
	}
	checkVersion("101:201")
}

func TestBrowseMarksTrackPlayable(t *testing.T) {
	c := testCatalog(t, map[string]string{
		"/meta/meta.json": `{"folders":[],"songs":[{"name":"Track.mp3","tags":{}}],"total":1}`,
	}, make(map[string]int))
	s := &service{}
	s.catalog.Store(c)
	body := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><getMetadata xmlns="http://www.sonos.com/Services/1.1"><id>music</id><index>0</index><count>1</count></getMetadata></s:Body></s:Envelope>`
	w := httptest.NewRecorder()
	s.serveSMAPI(w, httptest.NewRequest(http.MethodPost, "/smapi", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("getMetadata returned HTTP %d: %s", w.Code, w.Body.String())
	}

	var result struct {
		CanPlay bool `xml:"Body>getMetadataResponse>getMetadataResult>mediaMetadata>trackMetadata>canPlay"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.CanPlay {
		t.Fatal("browse track is missing an explicit canPlay=true")
	}
}

func TestRootBrowseMarksCollectionsEnumerable(t *testing.T) {
	page, err := (&catalog{}).browse(context.Background(), root, 0, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := xml.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Collections []struct {
			CanEnumerate bool `xml:"canEnumerate"`
		} `xml:"mediaCollection"`
	}
	if err := xml.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Collections) != 2 || !result.Collections[0].CanEnumerate || !result.Collections[1].CanEnumerate {
		t.Fatalf("both root collections must explicitly advertise canEnumerate=true: %s", data)
	}
}

func TestSongOnlyFoldersArePlayableAlbums(t *testing.T) {
	s := &service{}
	s.catalog.Store(testCatalog(t, map[string]string{
		"/meta/meta.json":        `{"folders":["Record","No Art","Mixed","Empty","Missing"],"songs":[]}`,
		"/meta/Record/meta.json": `{"folders":[],"cover":["music","../Covers/Front & #.jpg"],"songs":[{"name":"01.mp3","cover":["meta","Cover ä %.jpg"]},{"name":"02.mp3","cover":["music","../../outside.jpg"]}],"total":2}`,
		"/meta/No Art/meta.json": `{"folders":[],"songs":[{"name":"01.mp3"}],"total":1}`,
		"/meta/Mixed/meta.json":  `{"folders":["Disc"],"songs":[{"name":"01.mp3"}]}`,
		"/meta/Empty/meta.json":  `{"folders":[],"songs":[]}`,
	}, make(map[string]int)))
	call := func(operation, args string, result any) {
		t.Helper()
		body := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><` + operation + ` xmlns="http://www.sonos.com/Services/1.1">` + args + `</` + operation + `></s:Body></s:Envelope>`
		w := httptest.NewRecorder()
		s.serveSMAPI(w, httptest.NewRequest(http.MethodPost, "/smapi", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned HTTP %d: %s", operation, w.Code, w.Body.String())
		}
		if err := xml.Unmarshal(w.Body.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}
	checkCover := func(raw, wantPath string) {
		t.Helper()
		art, err := url.Parse(raw)
		if err != nil || art.Scheme != "https" || art.Host != "example.test" ||
			art.Path != wantPath || art.User != nil || art.Fragment != "" ||
			len(art.Query()) != 1 || art.Query().Get("sonos_art") != testArtworkToken {
			t.Fatalf("incorrect artwork URL for %q", wantPath)
		}
	}
	var listing struct {
		Collections []mediaCollection `xml:"Body>getMetadataResponse>getMetadataResult>mediaCollection"`
	}
	const firstPage = `<index>0</index><count>10</count>`
	call("getMetadata", `<id>music</id>`+firstPage, &listing)
	if len(listing.Collections) != 5 {
		t.Fatalf("got %d collections, want 5", len(listing.Collections))
	}
	album := listing.Collections[0]
	if album.Title != "Record" || album.Type != "album" || !album.CanPlay || !album.CanEnumerate || album.AlbumArtURI == nil {
		t.Fatalf("unexpected album metadata: %+v", album)
	}
	checkCover(*album.AlbumArtURI, "/music/Covers/Front & #.jpg")
	defaultArt := listing.Collections[1]
	if defaultArt.Type != "album" || defaultArt.AlbumArtURI == nil || *defaultArt.AlbumArtURI != "" {
		t.Fatalf("unexpected default artwork for %q", defaultArt.Title)
	}
	for _, collection := range listing.Collections[2:] {
		if collection.Type != "container" || collection.AlbumArtURI != nil {
			t.Errorf("%q has type %q, want container", collection.Title, collection.Type)
		}
	}
	albumID := `<id>` + album.ID + `</id>`
	var details struct {
		Collection mediaCollection `xml:"Body>getExtendedMetadataResponse>getExtendedMetadataResult>mediaCollection"`
	}
	call("getExtendedMetadata", albumID, &details)
	if details.Collection.ID != album.ID || details.Collection.Type != "album" || !details.Collection.CanPlay ||
		details.Collection.AlbumArtURI == nil || *details.Collection.AlbumArtURI != *album.AlbumArtURI {
		t.Fatalf("unexpected extended album metadata: %+v", details.Collection)
	}
	var playback struct {
		Tracks []mediaTrack `xml:"Body>getMetadataResponse>getMetadataResult>mediaMetadata"`
	}
	call("getMetadata", albumID+firstPage+`<recursive>true</recursive>`, &playback)
	tracks := playback.Tracks
	if len(tracks) != 2 || tracks[0].Title != "01.mp3" || tracks[1].Title != "02.mp3" || !tracks[0].Metadata.CanPlay || !tracks[1].Metadata.CanPlay {
		t.Fatalf("unexpected Play All tracks: %+v", tracks)
	}
	checkCover(tracks[0].Metadata.AlbumArtURI, "/meta/Record/Cover ä %.jpg")
	if tracks[1].Metadata.AlbumArtURI != "" {
		t.Fatal("track artwork escaped the music tree")
	}
	var trackDetails struct {
		Track mediaTrack `xml:"Body>getMediaMetadataResponse>getMediaMetadataResult"`
	}
	call("getMediaMetadata", "<id>"+tracks[0].ID+"</id>", &trackDetails)
	if trackDetails.Track.Metadata.AlbumArtURI != tracks[0].Metadata.AlbumArtURI {
		t.Fatal("track details and browse returned different artwork")
	}
}
