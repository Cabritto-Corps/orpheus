package librespot

import (
	"errors"
	"time"
)

// ErrTrackOccurrenceUnavailable indicates that the requested canonical context
// track occurrence could not be resolved or is not playable.
var ErrTrackOccurrenceUnavailable = errors.New("selected track occurrence is unavailable")

type TUICommandKind int

const (
	TUICommandPlayContext TUICommandKind = iota
	TUICommandPlayContextFromTrack
	TUICommandGetContextTracks
	TUICommandPause
	TUICommandResume
	TUICommandSeek
	TUICommandSkipNext
	TUICommandSkipPrev
	TUICommandSetVolume
	TUICommandShuffle
	TUICommandCycleRepeat
	TUICommandQueueRemove
	TUICommandQueueReorder
	TUICommandQueueJump
	TUICommandQueueAdd
	TUICommandQueueClear
	TUICommandPlayTrack
	TUICommandPlayStation
	TUICommandPlayTracks
)

// Queue commands address entries by VISIBLE position (up-next view, current
// entry excluded); track IDs can duplicate within a queue.
type TUICommand struct {
	Kind               TUICommandKind
	URI                string
	URIs               []string
	Seed               []PlaybackStateQueueEntry
	TrackID            string
	HasTrackOccurrence bool
	TrackOccurrence    int
	TrackUID           string
	Position           int64
	Volume             int
	ReqToken           int
	QueueIndex         int
	QueueTargetIndex   int
	ResultCh           chan<- ContextTracksResult
}

// ContextTracksResult replies to TUICommandGetContextTracks; ReqToken lets the
// TUI drop results that no longer match the open popup.
type ContextTracksResult struct {
	ReqToken int
	Entries  []PlaybackStateQueueEntry
}

type PlaybackStateQueueEntry struct {
	ID         string
	UID        string
	Name       string
	Artist     string
	AlbumID    string
	ArtistID   string
	DurationMS int
	ImageURL   string
	// Queued marks manual-queue entries; context rows cannot be edited.
	Queued bool
}

type PlaybackStateUpdate struct {
	DeviceName       string
	DeviceID         string
	TrackID          string
	Volume           int
	TrackName        string
	ArtistName       string
	AlbumName        string
	AlbumID          string
	ArtistID         string
	AlbumImageURL    string
	Playing          bool
	ProgressMS       int
	DurationMS       int
	ShuffleState     bool
	RepeatContext    bool
	RepeatTrack      bool
	Queue            []PlaybackStateQueueEntry
	QueueHasMore     bool
	QueueIncluded    bool
	QueueMetaPending bool
	ContextURI       string

	// Error carries a transport-level failure; the TUI surfaces it as playbackErr.
	Error string

	// StateGen is a monotonic owner-assigned snapshot sequence.
	StateGen uint64
	// OpGen correlates this update or failure with the owner operation generation.
	OpGen uint64
	// ReqToken echoes the originating TUI command request token when set.
	ReqToken int
	// EmittedAt records when the owner loop constructed this update.
	EmittedAt time.Time
	// TerminalError marks an authoritative terminal error retained until recovery.
	TerminalError bool
}
