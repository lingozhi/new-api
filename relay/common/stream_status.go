package common

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

type StreamEndReason string

const (
	StreamEndReasonNone                StreamEndReason = ""
	StreamEndReasonDone                StreamEndReason = "done"
	StreamEndReasonTimeout             StreamEndReason = "timeout"
	StreamEndReasonClientGone          StreamEndReason = "client_gone"
	StreamEndReasonScannerErr          StreamEndReason = "scanner_error"
	StreamEndReasonHandlerStop         StreamEndReason = "handler_stop"
	StreamEndReasonEOF                 StreamEndReason = "eof"
	StreamEndReasonPanic               StreamEndReason = "panic"
	StreamEndReasonPingFail            StreamEndReason = "ping_fail"
	StreamEndReasonInternalError       StreamEndReason = "internal_error"
	StreamEndReasonUpstreamFailed      StreamEndReason = "upstream_failed"
	StreamEndReasonTerminalClientError StreamEndReason = "terminal_client_error"
)

// ResponseOutcome is the protocol-level result of one response, independent of
// how the transport ended. Adaptors mark it from the events they already parse.
type ResponseOutcome string

const (
	ResponseOutcomeUnknown    ResponseOutcome = ""
	ResponseOutcomeCompleted  ResponseOutcome = "completed"
	ResponseOutcomeFailed     ResponseOutcome = "failed"
	ResponseOutcomeIncomplete ResponseOutcome = "incomplete"
	ResponseOutcomeCancelled  ResponseOutcome = "cancelled"
)

const maxStreamErrorEntries = 20

type StreamErrorEntry struct {
	Message   string
	Timestamp time.Time
}

type StreamSnapshot struct {
	EndReason          StreamEndReason
	EndError           error
	EndSource          string
	StartedAt          time.Time
	EndedAt            time.Time
	FirstDataAt        time.Time
	LastDataAt         time.Time
	UpstreamStatusCode int
	Errors             []StreamErrorEntry
	ErrorCount         int
}

type StreamStatus struct {
	EndReason          StreamEndReason
	EndError           error
	EndSource          string
	StartedAt          time.Time
	EndedAt            time.Time
	FirstDataAt        time.Time
	LastDataAt         time.Time
	UpstreamStatusCode int
	endOnce            sync.Once
	protocolTerminal   bool

	mu         sync.Mutex
	Errors     []StreamErrorEntry
	ErrorCount int

	response         ResponseOutcome
	errorCode        string
	errorType        string
	errorStatus      int
	incompleteReason string
	expectsTerminal  bool

	// noEvent records that the upstream ended the stream without a single data
	// event; nonEventText keeps the start of what it sent instead, and
	// noEventWritten the size of the client response at that point.
	noEvent        bool
	nonEventText   string
	noEventWritten int
}

// StreamOutcome holds classification facts only; upstream messages never
// enter it because they may contain credentials or request content.
type StreamOutcome struct {
	EndReason        StreamEndReason
	HasErrors        bool
	ExpectsTerminal  bool
	Response         ResponseOutcome
	ErrorCode        string
	ErrorType        string
	ErrorStatus      int
	IncompleteReason string
}

func NewStreamStatus() *StreamStatus {
	return &StreamStatus{StartedAt: time.Now()}
}

func (s *StreamStatus) SetEndReason(reason StreamEndReason, err error) {
	s.SetEndReasonWithSource(reason, err, "")
}

func (s *StreamStatus) SetEndReasonWithSource(reason StreamEndReason, err error, source string) {
	if s == nil {
		return
	}
	s.endOnce.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.EndReason = reason
		s.EndError = err
		s.EndSource = source
		s.EndedAt = time.Now()
	})
}

// SetProtocolTerminalEndReasonWithSource records a terminal protocol event
// that was already written successfully to the downstream client. Such an
// event is more authoritative than a concurrent scanner EOF/[DONE], timeout,
// or request-context cancellation observed around the same final flush.
func (s *StreamStatus) SetProtocolTerminalEndReasonWithSource(reason StreamEndReason, err error, source string) {
	if s == nil {
		return
	}
	// Consume the one-shot setter so a later scanner/ping outcome cannot
	// overwrite the protocol terminal recorded below.
	s.endOnce.Do(func() {})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.protocolTerminal {
		return
	}
	s.protocolTerminal = true
	s.EndReason = reason
	s.EndError = err
	s.EndSource = source
	s.EndedAt = time.Now()
}

// OverrideEndReasonIfNoProtocolTerminal records a post-scanner outcome such
// as a downstream disconnect or terminal-write failure. Scanner EOF/[DONE]
// may arrive first, but it must not hide a later failure before any protocol
// terminal was committed to the client.
func (s *StreamStatus) OverrideEndReasonIfNoProtocolTerminal(reason StreamEndReason, err error, source string) {
	if s == nil {
		return
	}
	s.endOnce.Do(func() {})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.protocolTerminal {
		return
	}
	s.EndReason = reason
	s.EndError = err
	s.EndSource = source
	s.EndedAt = time.Now()
}

func (s *StreamStatus) RecordDataReceived() {
	if s == nil {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FirstDataAt.IsZero() {
		s.FirstDataAt = now
	}
	s.LastDataAt = now
}

func (s *StreamStatus) RecordError(msg string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ErrorCount++
	if len(s.Errors) < maxStreamErrorEntries {
		s.Errors = append(s.Errors, StreamErrorEntry{
			Message:   msg,
			Timestamp: time.Now(),
		})
	}
}

// RequireTerminal declares that the protocol always ends with an explicit
// terminal event, so a stream that ends without one was cut short.
func (s *StreamStatus) RequireTerminal() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expectsTerminal = true
}

// MarkCompleted, MarkIncomplete and MarkCancelled keep the first terminal seen;
// MarkFailed always wins because an error after completion is still a failure.
func (s *StreamStatus) MarkCompleted() {
	s.markTerminal(ResponseOutcomeCompleted, "")
}

func (s *StreamStatus) MarkIncomplete(reason string) {
	s.markTerminal(ResponseOutcomeIncomplete, reason)
}

func (s *StreamStatus) MarkCancelled() {
	s.markTerminal(ResponseOutcomeCancelled, "")
}

func (s *StreamStatus) markTerminal(outcome ResponseOutcome, incompleteReason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.response != ResponseOutcomeUnknown {
		return
	}
	s.response = outcome
	s.incompleteReason = incompleteReason
}

// MarkFailed records a protocol failure. Empty details never erase details
// recorded earlier, so a bare error envelope keeps the structured error.
func (s *StreamStatus) MarkFailed(code, errorType string, status int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.response = ResponseOutcomeFailed
	if code != "" {
		s.errorCode = code
	}
	if errorType != "" {
		s.errorType = errorType
	}
	if status != 0 {
		s.errorStatus = status
	}
}

// MarkNoEvent records that the stream carried no data event, with the start
// of any other text the upstream sent, such as a JSON error body, and the
// size of the client response when the stream ended.
func (s *StreamStatus) MarkNoEvent(nonEventText string, written int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noEvent = true
	s.nonEventText = nonEventText
	s.noEventWritten = written
}

// WroteAfterNoEvent reports whether the client response grew after a stream
// without events ended, as when a converting handler closes the client's
// stream with its own final chunk.
func (s *StreamStatus) WroteAfterNoEvent(written int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.noEvent && written > s.noEventWritten
}

// EndedWithoutEvent reports whether the upstream ended the stream before
// sending a single data event. A client that left first does not count,
// because the upstream may still have been working on the request.
func (s *StreamStatus) EndedWithoutEvent() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.noEvent && s.EndReason != StreamEndReasonClientGone && s.EndReason != StreamEndReasonPingFail
}

// FailedOrInterrupted distinguishes an upstream failure or missing terminal
// event from a completed reply and a client disconnect. It says nothing
// about whether the stream delivered any output before it ended.
func (s *StreamStatus) FailedOrInterrupted() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Only upstream decoders that track output and require a terminal event
	// can distinguish an interrupted generation from a valid empty result.
	if !s.expectsTerminal || s.EndReason == StreamEndReasonClientGone || s.EndReason == StreamEndReasonPingFail {
		return false
	}
	if s.noEvent {
		return true
	}
	switch s.response {
	case ResponseOutcomeFailed, ResponseOutcomeIncomplete:
		return true
	case ResponseOutcomeUnknown:
		// A downstream write failure can stop the handler before the
		// upstream finishes. Only an upstream interruption qualifies.
		return s.EndReason == StreamEndReasonTimeout || s.EndReason == StreamEndReasonScannerErr ||
			s.EndReason == StreamEndReasonEOF || s.EndReason == StreamEndReasonDone
	}
	return false
}

// NonEventText returns what the upstream sent outside SSE events in a stream
// that carried none.
func (s *StreamStatus) NonEventText() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nonEventText
}

func (s *StreamStatus) ResponseOutcome() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.response)
}

func (s *StreamStatus) ResponseFailed() bool {
	return s.ResponseOutcome() == string(ResponseOutcomeFailed)
}

func (s *StreamStatus) OutcomeSnapshot() StreamOutcome {
	if s == nil {
		return StreamOutcome{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return StreamOutcome{
		EndReason:        s.EndReason,
		HasErrors:        s.ErrorCount > 0,
		ExpectsTerminal:  s.expectsTerminal,
		Response:         s.response,
		ErrorCode:        s.errorCode,
		ErrorType:        s.errorType,
		ErrorStatus:      s.errorStatus,
		IncompleteReason: s.incompleteReason,
	}
}

func (s *StreamStatus) HasErrors() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ErrorCount > 0
}

func (s *StreamStatus) TotalErrorCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ErrorCount
}

func (s *StreamStatus) Snapshot() StreamSnapshot {
	if s == nil {
		return StreamSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	errors := make([]StreamErrorEntry, len(s.Errors))
	copy(errors, s.Errors)
	return StreamSnapshot{
		EndReason:          s.EndReason,
		EndError:           s.EndError,
		EndSource:          s.EndSource,
		StartedAt:          s.StartedAt,
		EndedAt:            s.EndedAt,
		FirstDataAt:        s.FirstDataAt,
		LastDataAt:         s.LastDataAt,
		UpstreamStatusCode: s.UpstreamStatusCode,
		Errors:             errors,
		ErrorCount:         s.ErrorCount,
	}
}

func (s *StreamStatus) IsNormalEnd() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.EndReason == StreamEndReasonDone ||
		s.EndReason == StreamEndReasonEOF ||
		s.EndReason == StreamEndReasonHandlerStop
}

func (s *StreamStatus) Summary() string {
	if s == nil {
		return "StreamStatus<nil>"
	}
	b := &strings.Builder{}
	s.mu.Lock()
	fmt.Fprintf(b, "reason=%s", s.EndReason)
	if s.EndSource != "" {
		fmt.Fprintf(b, " source=%s", s.EndSource)
	}
	if s.EndError != nil {
		fmt.Fprintf(b, " end_error=%q", s.EndError.Error())
	}
	if !s.StartedAt.IsZero() {
		endAt := s.EndedAt
		if endAt.IsZero() {
			endAt = time.Now()
		}
		fmt.Fprintf(b, " elapsed_ms=%d", endAt.Sub(s.StartedAt).Milliseconds())
	}
	if s.UpstreamStatusCode != 0 {
		fmt.Fprintf(b, " upstream_status=%d", s.UpstreamStatusCode)
	}
	if !s.FirstDataAt.IsZero() && !s.StartedAt.IsZero() {
		fmt.Fprintf(b, " first_data_ms=%d", s.FirstDataAt.Sub(s.StartedAt).Milliseconds())
	}
	if !s.LastDataAt.IsZero() && !s.StartedAt.IsZero() {
		fmt.Fprintf(b, " last_data_ms=%d", s.LastDataAt.Sub(s.StartedAt).Milliseconds())
	}
	if s.ErrorCount > 0 {
		fmt.Fprintf(b, " soft_errors=%d", s.ErrorCount)
	}
	s.mu.Unlock()
	return b.String()
}
