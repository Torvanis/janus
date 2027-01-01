//go:build fips

package chatgpt

import (
	"context"

	"github.com/torvanis/janus/internal/voice"
)

// Supported is false in the FIPS edition: WebRTC checks its addresses (STUN)
// with HMAC-SHA1, and its encryption is not the validated module's.
const Supported = false

// Dial refuses.
func Dial(context.Context, Config) (voice.Link, error) { return nil, ErrUnsupported }
