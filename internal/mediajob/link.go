package mediajob

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"time"
)

// Signed links to stored media. A link names one file and when it stops
// working, and carries an HMAC over both, so it works without a Janus
// credential (a browser, an <img> tag) until it expires. The key is a
// subkey of the instance encryption key, so every replica agrees on it and
// it never doubles as the encryption key.

// LinkKeyLabel is the crypto.Cipher.DeriveKey label for the link key.
const LinkKeyLabel = "media-links"

// SignLink returns the signature for file id valid until expires.
func SignLink(key []byte, id string, expires time.Time) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("janus-media-v1\x00" + id + "\x00" + strconv.FormatInt(expires.Unix(), 10)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyLink checks a link's signature and expiry. expiresUnix is the
// link's "expires" query value.
func VerifyLink(key []byte, id, expiresUnix, sig string, now time.Time) bool {
	if len(key) == 0 || sig == "" {
		return false
	}
	exp, err := strconv.ParseInt(expiresUnix, 10, 64)
	if err != nil || exp <= 0 {
		return false
	}
	expires := time.Unix(exp, 0)
	if !now.Before(expires) {
		return false
	}
	want := SignLink(key, id, expires)
	return hmac.Equal([]byte(want), []byte(sig))
}
