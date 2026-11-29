package recorders

import "github.com/bililive-go/bililive-go/src/pkg/events"

const (
	RecorderStart                 events.EventType = "RecorderStart"
	RecorderStop                  events.EventType = "RecorderStop"
	RecorderRestart               events.EventType = "RecorderRestart"
	RecorderStopRequested         events.EventType = "RecorderStopRequested"
	RecorderRecordingStateChanged events.EventType = "RecorderRecordingStateChanged"
)
