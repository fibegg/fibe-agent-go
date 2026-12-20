package stores

import (
	"errors"
	"regexp"
	"strconv"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	// MessagePageMaxLimit is the maximum allowed `limit` query value on paged message endpoints.
	MessagePageMaxLimit = 500
)

var (
	// ErrInvalidPageLimit matches NestJS BadRequestException message for invalid `limit`.
	ErrInvalidPageLimit = errors.New("limit must be an integer from 1 to 500")

	// ErrInvalidPageBefore matches NestJS BadRequestException message for invalid `before`.
	ErrInvalidPageBefore = errors.New("before must be a message id")

	digitsOnlyRe = regexp.MustCompile(`^\d+$`)
)

// MessagePageQuery holds validated optional pagination parameters for message history.
type MessagePageQuery struct {
	// Limit selects the newest Limit messages in the range; nil returns all in range.
	Limit *int
	// Before selects only messages strictly before the message with this ID.
	Before *string
}

// MessagePage is a chronological slice (oldest first) of stored messages plus pagination indicator.
type MessagePage struct {
	Messages []types.StoredMessage
	HasMore  bool
}

// ParseMessagePageQuery validates raw `limit` and `before` query parameter values (e.g. from url.Values).
// Returns (nil, nil) when neither parameter is present (unpaged full-history response).
func ParseMessagePageQuery(rawLimit, rawBefore []string) (*MessagePageQuery, error) {
	if len(rawLimit) == 0 && len(rawBefore) == 0 {
		return nil, nil
	}
	q := &MessagePageQuery{}
	if len(rawLimit) > 0 {
		if len(rawLimit) != 1 || !digitsOnlyRe.MatchString(rawLimit[0]) {
			return nil, ErrInvalidPageLimit
		}
		n, err := strconv.Atoi(rawLimit[0])
		if err != nil || n < 1 || n > MessagePageMaxLimit {
			return nil, ErrInvalidPageLimit
		}
		q.Limit = &n
	}
	if len(rawBefore) > 0 {
		if len(rawBefore) != 1 || rawBefore[0] == "" {
			return nil, ErrInvalidPageBefore
		}
		before := rawBefore[0]
		q.Before = &before
	}
	return q, nil
}

// SliceMessagePage selects a chronological page (oldest first) from messages.
// Returns (nil, false) when query.Before names no stored message.
func SliceMessagePage(messages []types.StoredMessage, query MessagePageQuery) (*MessagePage, bool) {
	end := len(messages)
	if query.Before != nil {
		found := -1
		for i := range messages {
			if messages[i].ID == *query.Before {
				found = i
				break
			}
		}
		if found < 0 {
			return nil, false
		}
		end = found
	}
	start := 0
	if query.Limit != nil && end-*query.Limit > 0 {
		start = end - *query.Limit
	}
	out := make([]types.StoredMessage, end-start)
	for i := start; i < end; i++ {
		out[i-start] = CloneStoredMessage(messages[i])
	}
	return &MessagePage{
		Messages: out,
		HasMore:  start > 0,
	}, true
}

// EnrichMessagesWithActivityUsage projects StoredMessages into PublicMessages and attaches
// matching ActivityStore TokenUsage onto assistant messages carrying an ActivityID.
func EnrichMessagesWithActivityUsage(
	messages []types.StoredMessage,
	activities []types.StoredActivityEntry,
) []types.PublicMessage {
	usageByActivityID := make(map[string]types.TokenUsage, len(activities))
	for _, a := range activities {
		if a.Usage != nil {
			usageByActivityID[a.ID] = *a.Usage
		}
	}
	out := make([]types.PublicMessage, len(messages))
	for i, stored := range messages {
		pub := types.ToPublicMessage(CloneStoredMessage(stored))
		if pub.Role == "assistant" && pub.ActivityID != "" {
			if u, ok := usageByActivityID[pub.ActivityID]; ok {
				cp := u
				pub.Usage = &cp
			}
		}
		out[i] = pub
	}
	return out
}
