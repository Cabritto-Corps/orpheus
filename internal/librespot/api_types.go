package librespot

type ApiResponseStatusTrack struct {
	Name          string   `json:"name"`
	ArtistNames   []string `json:"artist_names"`
	AlbumName     string   `json:"album_name"`
	AlbumID       string   `json:"album_id,omitempty"`
	ArtistID      string   `json:"artist_id,omitempty"`
	AlbumCoverUrl *string  `json:"album_cover_url"`
	Position      int64    `json:"position"`
}
