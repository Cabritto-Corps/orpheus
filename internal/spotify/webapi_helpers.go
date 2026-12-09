package spotify

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	spotifyapi "github.com/zmb3/spotify/v2"
)

type PlaylistTotalWire struct {
	Total int `json:"total"`
}

type PlaylistSummaryWire struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	URI           string            `json:"uri"`
	Collaborative bool              `json:"collaborative"`
	Owner         PlaylistOwnerWire `json:"owner"`
	Images        []PlaylistImage   `json:"images"`
	Tracks        PlaylistTotalWire `json:"tracks"`
	Items         PlaylistTotalWire `json:"items"`
}

type PlaylistOwnerWire struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type PlaylistImage struct {
	URL    string `json:"url"`
	Height int    `json:"height"`
	Width  int    `json:"width"`
}

func imagePixelSize(width, height int) int {
	if width > 0 {
		return width
	}
	return height
}

func sdkImagesToPlaylistImages(images []spotifyapi.Image) []PlaylistImage {
	converted := make([]PlaylistImage, 0, len(images))
	for _, img := range images {
		converted = append(converted, PlaylistImage{URL: img.URL, Height: int(img.Height), Width: int(img.Width)})
	}
	return converted
}

func pickDisplayImageURL(images []PlaylistImage) string {
	best := ""
	bestSize := 0
	fallback := ""
	for _, img := range images {
		url := strings.TrimSpace(img.URL)
		if url == "" {
			continue
		}
		size := imagePixelSize(img.Width, img.Height)
		if size <= 0 {
			if fallback == "" {
				fallback = url
			}
			continue
		}
		if size > bestSize {
			best = url
			bestSize = size
		}
	}
	if best != "" {
		return best
	}
	return fallback
}

type PlaylistItemWire struct {
	ID         string `json:"id"`
	URI        string `json:"uri"`
	Name       string `json:"name"`
	DurationMS int    `json:"duration_ms"`
	Artists    []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"artists"`
	Album struct {
		ID     string          `json:"id"`
		Name   string          `json:"name"`
		Images []PlaylistImage `json:"images"`
	} `json:"album"`
}

func QueueItemFromWire(entry *PlaylistItemWire) QueueItem {
	if entry == nil {
		return QueueItem{}
	}
	artists := make([]string, 0, len(entry.Artists))
	firstArtistID := ""
	for _, artist := range entry.Artists {
		if firstArtistID == "" && strings.TrimSpace(artist.ID) != "" {
			firstArtistID = strings.TrimSpace(artist.ID)
		}
		if name := strings.TrimSpace(artist.Name); name != "" {
			artists = append(artists, name)
		}
	}
	return QueueItem{
		ID:         entry.ID,
		Name:       entry.Name,
		Artist:     strings.Join(artists, ", "),
		Album:      entry.Album.Name,
		AlbumID:    strings.TrimSpace(entry.Album.ID),
		ArtistID:   firstArtistID,
		DurationMS: entry.DurationMS,
		ImageURL:   pickDisplayImageURL(entry.Album.Images),
	}
}

func DecodeTrackContextResponse(resp *http.Response) (*ContextTargetInfo, error) {
	var wire PlaylistItemWire
	if err := DecodeWebAPIResponse(resp, "track context", &wire); err != nil {
		return nil, err
	}
	item := QueueItemFromWire(&wire)
	return &ContextTargetInfo{
		AlbumID:    item.AlbumID,
		AlbumName:  item.Album,
		ArtistID:   item.ArtistID,
		ArtistName: item.Artist,
		ImageURL:   item.ImageURL,
	}, nil
}

func DecodeAlbumContextResponse(resp *http.Response) (*ContextTargetInfo, error) {
	var wire struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Artists []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"artists"`
		Images []PlaylistImage `json:"images"`
	}
	if err := DecodeWebAPIResponse(resp, "album context", &wire); err != nil {
		return nil, err
	}
	artists := make([]string, 0, len(wire.Artists))
	firstArtistID := ""
	for _, artist := range wire.Artists {
		if firstArtistID == "" && strings.TrimSpace(artist.ID) != "" {
			firstArtistID = strings.TrimSpace(artist.ID)
		}
		if name := strings.TrimSpace(artist.Name); name != "" {
			artists = append(artists, name)
		}
	}
	return &ContextTargetInfo{
		AlbumID:    strings.TrimSpace(wire.ID),
		AlbumName:  wire.Name,
		ArtistID:   firstArtistID,
		ArtistName: strings.Join(artists, ", "),
		ImageURL:   pickDisplayImageURL(wire.Images),
	}, nil
}

type PlaylistEntryWire struct {
	Item  *PlaylistItemWire `json:"item"`
	Track *PlaylistItemWire `json:"track"`
}

func (e PlaylistEntryWire) ResolvedItem() *PlaylistItemWire {
	if e.Item != nil {
		return e.Item
	}
	return e.Track
}

func PlaylistCount(itemsTotal, tracksTotal int) int {
	if itemsTotal > tracksTotal {
		return itemsTotal
	}
	return tracksTotal
}

func DecodeWebAPIJSON(resp *http.Response, successStatus int, out any, statusErr func(int, string) error) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != successStatus {
		return statusErr(resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}

// DecodeWebAPIResponse decodes a 200 OK JSON body or returns a typed
// *HTTPStatusError with parsed Retry-After and bounded sanitized diagnostic.
func DecodeWebAPIResponse(resp *http.Response, endpoint string, out any) error {
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return NewHTTPStatusError(endpoint, resp, body)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", endpoint, err)
	}
	return nil
}
