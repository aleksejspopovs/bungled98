package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	soapNamespace  = "http://schemas.xmlsoap.org/soap/envelope/"
	smapiNamespace = "http://www.sonos.com/Services/1.1"
	maxPageSize    = 200
)

type service struct {
	catalog    atomic.Pointer[catalog]
	playbackDB *sql.DB
}

// refreshCatalog is called by the service loop, which serializes cache replacements.
func (s *service) refreshCatalog(force bool) error {
	old := s.catalog.Load()
	music, musicErr := old.fetch(rootMusicIndex)
	playlists, playlistErr := old.fetch(rootPlaylistIndex)
	err := errors.Join(musicErr, playlistErr)
	musicVersion, playlistVersion := old.musicVersion, old.playlistVersion
	if musicErr == nil && music.LastUpdated != "" {
		musicVersion = music.LastUpdated
	}
	if playlistErr == nil && playlists.LastUpdated != "" {
		playlistVersion = playlists.LastUpdated
	}
	if !force && musicVersion == old.musicVersion && playlistVersion == old.playlistVersion {
		return err
	}

	fresh := newCatalog(old.upstream, old.client)
	fresh.musicVersion, fresh.playlistVersion = musicVersion, playlistVersion
	if musicErr == nil && music.LastUpdated == musicVersion {
		fresh.cacheDocument(rootMusicIndex, music)
	}
	if playlistErr == nil && playlists.LastUpdated == playlistVersion {
		fresh.cacheDocument(rootPlaylistIndex, playlists)
	}
	s.catalog.Store(fresh)
	log.Print("Purged upstream metadata cache")
	return err
}

type soapEnvelope struct {
	XMLName xml.Name `xml:"http://schemas.xmlsoap.org/soap/envelope/ Envelope"`
	Body    struct {
		Calls []soapCall `xml:",any"`
	} `xml:"http://schemas.xmlsoap.org/soap/envelope/ Body"`
}

type soapCall struct {
	XMLName   xml.Name
	ID        string `xml:"id"`
	Index     int32  `xml:"index"`
	Count     *int32 `xml:"count"`
	Recursive bool   `xml:"recursive"`
}

type lastUpdate struct {
	Catalog   string `xml:"catalog"`
	Favorites string `xml:"favorites"`
}

type extendedMetadata struct {
	Item mediaEntry `xml:",any"`
}

type mediaList struct {
	Index int          `xml:"index"`
	Count int          `xml:"count"`
	Total int          `xml:"total"`
	Items []mediaEntry `xml:",any"`
}

type mediaEntry struct {
	Track      *mediaTrack      `xml:"mediaMetadata,omitempty"`
	Collection *mediaCollection `xml:"mediaCollection,omitempty"`
}

func (m mediaEntry) MarshalXML(enc *xml.Encoder, _ xml.StartElement) error {
	if m.Track != nil {
		return enc.EncodeElement(m.Track, xml.StartElement{Name: xml.Name{Local: "mediaMetadata"}})
	}
	return enc.EncodeElement(m.Collection, xml.StartElement{Name: xml.Name{Local: "mediaCollection"}})
}

type mediaCollection struct {
	ID           string  `xml:"id"`
	Type         string  `xml:"itemType"`
	Title        string  `xml:"title"`
	CanPlay      bool    `xml:"canPlay,omitempty"`
	CanEnumerate bool    `xml:"canEnumerate"`
	AlbumArtURI  *string `xml:"albumArtURI,omitempty"`
}

type mediaTrack struct {
	ID       string        `xml:"id"`
	Type     string        `xml:"itemType"`
	Title    string        `xml:"title"`
	MIMEType string        `xml:"mimeType"`
	Metadata trackMetadata `xml:"trackMetadata"`
}

type trackMetadata struct {
	Artist      string `xml:"artist,omitempty"`
	Album       string `xml:"album,omitempty"`
	AlbumArtURI string `xml:"albumArtURI,omitempty"`
	TrackNumber int64  `xml:"trackNumber,omitempty"`
	CanPlay     bool   `xml:"canPlay"`
}

func (c *catalog) mediaEntry(ctx context.Context, i item) mediaEntry {
	if i.kind != track {
		collection := &mediaCollection{ID: i.id, Type: "container", Title: displayText(i.title), CanEnumerate: true}
		if i.kind == playlist {
			collection.Type = "playlist"
		}
		collection.CanPlay = i.kind == playlist || i.kind == musicFolder && i.path != ""
		if i.kind == musicFolder && i.path != "" && ctx.Err() == nil {
			// A missing child index should not prevent browsing the parent.
			doc, err := c.load(ctx, i.musicIndex())
			if err == nil && len(doc.Songs) > 0 && len(doc.Folders)+len(doc.Playlists)+len(doc.Tracks) == 0 {
				collection.Type = "album"
				artwork := c.coverURL(i.path, doc.Cover)
				collection.AlbumArtURI = &artwork // An empty URI selects Sonos's default artwork.
			}
		}
		return mediaEntry{Collection: collection}
	}
	title := i.tags["title"]
	if strings.TrimSpace(title) == "" {
		title = i.title
	}
	number, _, _ := strings.Cut(i.tags["tracknumber"], "/")
	trackNumber, err := strconv.ParseInt(strings.TrimSpace(number), 10, 32)
	if err != nil {
		trackNumber = 0
	}
	return mediaEntry{Track: &mediaTrack{
		ID: i.id, Type: "track", Title: displayText(title), MIMEType: audioType(i.path),
		Metadata: trackMetadata{
			Artist: displayText(i.tags["artist"]), Album: displayText(i.tags["album"]),
			AlbumArtURI: c.coverURL(path.Dir(i.path), i.cover),
			TrackNumber: max(0, trackNumber),
			CanPlay:     true,
		},
	}}
}

func displayText(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

func audioType(file string) string {
	switch strings.ToLower(path.Ext(file)) {
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".m4a", ".mp4":
		return "audio/mp4"
	case ".wav":
		return "audio/wav"
	default:
		return "application/octet-stream"
	}
}

type browsePage struct {
	offset int
	left   int
	items  []item
}

func (p *browsePage) add(items []item) {
	skip := min(p.offset, len(items))
	p.offset -= skip
	items = items[skip:]
	take := min(p.left, len(items))
	p.items = append(p.items, items[:take]...)
	p.left -= take
}

func (c *catalog) flatten(ctx context.Context, parent item, page *browsePage) (int, error) {
	children, scannedTotal, err := c.children(ctx, parent)
	if err != nil {
		return 0, err
	}
	hasTotal := parent.kind == musicFolder && scannedTotal != nil && *scannedTotal > 0
	if hasTotal && page.offset >= *scannedTotal {
		page.offset -= *scannedTotal
		return *scannedTotal, nil
	}

	// Match the browser's folder playback order: files first, then subfolders.
	total := 0
	for _, child := range children {
		if child.kind == track {
			page.add([]item{child})
			total++
		}
	}
	for _, child := range children {
		if child.kind == track {
			continue
		}
		if hasTotal && page.left == 0 {
			return *scannedTotal, nil
		}
		count, err := c.flatten(ctx, child, page)
		if err != nil {
			return 0, err
		}
		total += count
	}
	return total, nil
}

func (c *catalog) browse(ctx context.Context, parent item, index, count int, recursive bool) (mediaList, error) {
	page := browsePage{offset: index, left: count}
	var total int
	if recursive && parent.kind != playlist {
		var err error
		total, err = c.flatten(ctx, parent, &page)
		if err != nil {
			return mediaList{}, err
		}
	} else {
		children, _, err := c.children(ctx, parent)
		if err != nil {
			return mediaList{}, err
		}
		total = len(children)
		page.add(children)
	}
	list := mediaList{Index: index, Count: len(page.items), Total: total, Items: make([]mediaEntry, len(page.items))}
	var lookups sync.WaitGroup
	slots := make(chan struct{}, 8)
	for index, child := range page.items {
		if child.kind != musicFolder || child.path == "" {
			list.Items[index] = c.mediaEntry(ctx, child)
			continue
		}
		// Cold pages can require one index fetch per folder.
		slots <- struct{}{}
		lookups.Add(1)
		go func() {
			defer lookups.Done()
			defer func() { <-slots }()
			list.Items[index] = c.mediaEntry(ctx, child)
		}()
	}
	lookups.Wait()
	return list, nil
}

type smapiResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *smapiResponseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (s *service) serveSMAPI(response http.ResponseWriter, r *http.Request) {
	w := &smapiResponseWriter{ResponseWriter: response}
	started := time.Now()
	operation := "unknown"
	defer func() {
		log.Printf("SMAPI operation=%.80q status=%d duration=%s", operation, w.status, time.Since(started).Round(time.Millisecond))
	}()

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	defer r.Body.Close()
	decoder := xml.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	var request soapEnvelope
	if err := decoder.Decode(&request); err != nil || len(request.Body.Calls) != 1 {
		writeFault(w, "s:Client", "Invalid SOAP request")
		return
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeFault(w, "s:Client", "Invalid SOAP request")
		return
	}
	call := request.Body.Calls[0]
	operation = call.XMLName.Local
	if call.XMLName.Space != smapiNamespace {
		writeFault(w, "s:Client", "Invalid SMAPI namespace")
		return
	}
	c := s.catalog.Load()
	switch call.XMLName.Local {
	case "getLastUpdate":
		version := c.version()
		writeResponse(w, call, struct {
			Result lastUpdate `xml:"getLastUpdateResult"`
		}{lastUpdate{Catalog: version, Favorites: version}})
	case "getMetadata", "getExtendedMetadata", "getMediaMetadata", "getMediaURI":
		c.serveItem(ctx, w, call)
	default:
		writeFault(w, "s:Client", "Unsupported SMAPI operation")
	}
}

func (c *catalog) serveItem(ctx context.Context, w http.ResponseWriter, call soapCall) {
	if call.XMLName.Local == "getMetadata" && (call.Index < 0 || call.Count == nil || *call.Count < 0) {
		writeFault(w, "s:Client", "Invalid pagination")
		return
	}
	item, err := c.resolve(ctx, call.ID)
	if err != nil {
		writeCatalogFault(w, err)
		return
	}
	switch call.XMLName.Local {
	case "getMetadata":
		list, err := c.browse(ctx, item, int(call.Index), min(int(*call.Count), maxPageSize), call.Recursive)
		if err != nil {
			writeCatalogFault(w, err)
			return
		}
		writeResponse(w, call, struct {
			Result mediaList `xml:"getMetadataResult"`
		}{list})
	case "getExtendedMetadata":
		writeResponse(w, call, struct {
			Result extendedMetadata `xml:"getExtendedMetadataResult"`
		}{extendedMetadata{Item: c.mediaEntry(ctx, item)}})
	case "getMediaMetadata":
		if item.kind != track {
			writeCatalogFault(w, errNotFound)
			return
		}
		writeResponse(w, call, struct {
			Result *mediaTrack `xml:"getMediaMetadataResult"`
		}{c.mediaEntry(ctx, item).Track})
	case "getMediaURI":
		if item.kind != track {
			writeCatalogFault(w, errNotFound)
			return
		}
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(c.upstream.user+":"+c.upstream.password))
		writeResponse(w, call, struct {
			Result  string       `xml:"getMediaURIResult"`
			Headers []httpHeader `xml:"httpHeaders>httpHeader"`
		}{c.mediaURL(item), []httpHeader{{Name: "Authorization", Value: auth}}})
	}
}

type httpHeader struct {
	Name  string `xml:"header"`
	Value string `xml:"value"`
}

func writeCatalogFault(w http.ResponseWriter, err error) {
	if errors.Is(err, errNotFound) {
		writeFault(w, "Client.ItemNotFound", "Item not found")
		return
	}
	log.Printf("catalog request failed: %v", err)
	writeFault(w, "Server.ServiceUnavailable", "Catalog temporarily unavailable")
}

func writeResponse(w http.ResponseWriter, call soapCall, response any) {
	writeSOAP(w, http.StatusOK, xml.Name{Space: smapiNamespace, Local: call.XMLName.Local + "Response"}, response)
}

func writeFault(w http.ResponseWriter, code, message string) {
	writeSOAP(w, http.StatusInternalServerError, xml.Name{Local: "s:Fault"}, struct {
		Code    string `xml:"faultcode"`
		Message string `xml:"faultstring"`
	}{code, message})
}

func writeSOAP(w http.ResponseWriter, status int, name xml.Name, response any) {
	var body bytes.Buffer
	body.WriteString(xml.Header + `<s:Envelope xmlns:s="` + soapNamespace + `"><s:Body>`)
	if err := xml.NewEncoder(&body).EncodeElement(response, xml.StartElement{Name: name}); err != nil {
		log.Printf("encoding SOAP response: %v", err)
		http.Error(w, "Could not encode response", http.StatusInternalServerError)
		return
	}
	body.WriteString(`</s:Body></s:Envelope>`)
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}
