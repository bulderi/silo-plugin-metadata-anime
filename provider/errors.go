package provider

import (
	"errors"
	"strings"
)

// Sentinel errors mapped onto gRPC statuses by main.go to follow Silo's bulk
// enrichment contract:
//   - ErrRateLimited  -> RESOURCE_EXHAUSTED (pause and retry later)
//   - ErrUnavailable  -> UNAVAILABLE (outage, retry later)
//   - ErrKeyRejected  -> UNAUTHENTICATED (configured MAL client ID rejected)
//   - ErrUnusableAnswer -> INTERNAL (garbled upstream payload for one item)
var (
	ErrRateLimited    = errors.New("upstream rate limit reached")
	ErrUnavailable    = errors.New("upstream service unavailable")
	ErrKeyRejected    = errors.New("upstream rejected credentials")
	ErrUnusableAnswer = errors.New("upstream returned unusable data")
)

const maxErrorText = 512

// ErrorText returns err's message cut to a length that is safe to log or send
// to Silo. Upstream answers can put megabytes of their own text in an error.
func ErrorText(err error) string {
	text := err.Error()
	if len(text) <= maxErrorText {
		return text
	}
	return strings.ToValidUTF8(text[:maxErrorText], "") + "..."
}
