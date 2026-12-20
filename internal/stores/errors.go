package stores

import "errors"

var (
	// ErrStoreGenerationChanged indicates the conversation's store generation no longer matches or cannot publish.
	ErrStoreGenerationChanged = errors.New("STORE_GENERATION_CHANGED")

	// ErrRequestIDConflict indicates a requestId was reused with a different request fingerprint or non-request message.
	ErrRequestIDConflict = errors.New("REQUEST_ID_CONFLICT")

	// ErrRequestOutcomeUnknown indicates the prior outcome of requestId cannot be safely confirmed.
	ErrRequestOutcomeUnknown = errors.New("REQUEST_OUTCOME_UNKNOWN")

	// ErrHistoryUnavailable indicates message history is retired or corrupt and cannot admit deliveries.
	ErrHistoryUnavailable = errors.New("Cannot admit delivery with unavailable message history")

	// ErrStoreClosed indicates a checkpoint was attempted on a closed or quiesced store.
	ErrStoreClosed = errors.New("Cannot checkpoint a closed store")

	// ErrStoreRetired indicates a checkpoint was attempted on a retired store.
	ErrStoreRetired = errors.New("Cannot checkpoint a retired store")

	// ErrRequestMessageExists indicates a message with the given requestId already exists in the store.
	ErrRequestMessageExists = errors.New("request message already exists")
)

// DeliveryError wraps a sentinel delivery error with optional context fields for HTTP/orchestrator callers.
type DeliveryError struct {
	Err            error
	MessageID      string
	ConversationID string
	ExecutionState string
}

func (e *DeliveryError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *DeliveryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
