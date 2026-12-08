package tui

import (
	"fmt"

	tea "charm.land/bubbletea/v2"
)

type kittyOverlayWakeMsg struct {
	imgs *imgCache
}

type terminalBGWakeMsg struct {
	imgs *imgCache
	spec string
}

// Bubble Tea applies this filter on its event loop before handling RawMsg.
// Wakeups carry no selected payload, so delayed commands cannot bypass the
// latest queued terminal intent.
func terminalDeliveryFilter(_ tea.Model, msg tea.Msg) tea.Msg {
	switch msg := msg.(type) {
	case kittyOverlayWakeMsg:
		if msg.imgs == nil {
			return nil
		}
		frame, _ := msg.imgs.deliverLatestOverlayFrame()
		purgeID := msg.imgs.pendingKittyPurge()
		if purgeID != 0 {
			frame.bytes += deleteKittyImageData(purgeID)
		}
		if frame.bytes == "" {
			return nil
		}
		msg.imgs.clearPendingKittyPurge(purgeID)
		return tea.Raw(frameKittyBytes(frame.bytes))()
	case terminalBGWakeMsg:
		spec := msg.spec
		if msg.imgs != nil {
			var ok bool
			spec, ok = msg.imgs.deliverLatestTerminalBG()
			if !ok {
				return nil
			}
		}
		if spec == "" {
			return nil
		}
		return tea.Raw(fmt.Sprintf("\x1b]11;%s\x1b\\", spec))()
	default:
		return msg
	}
}
