package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"time"
)

const (
	continuationTTL       = 5 * time.Minute
	continuationPrefixLen = 8 + 8 // expiry (Unix seconds) and the trace reference
	continuationTweetMax  = 20
)

type continuedTweetKey struct{}

type traceContinuations [32]byte

var httpContinuations = newTraceContinuations()

func newTraceContinuations() traceContinuations {
	var key traceContinuations
	rand.Read(key[:])
	return key
}

// The same raw URL (after trimming) must be used for Full. Sign the resolved
// tweet ID as well, so an article alias continues the exact quick result even
// if its resolution changes. Neither the raw URL nor its digest is returned.
func (key *traceContinuations) issue(traceID, tweetID, rawURL string, now time.Time) string {
	if len(traceID) != 8 || !validID(tweetID) {
		return ""
	}
	var buf [continuationPrefixLen + continuationTweetMax + sha256.Size]byte
	binary.BigEndian.PutUint64(buf[:8], uint64(now.Add(continuationTTL).Unix()))
	copy(buf[8:continuationPrefixLen], traceID)
	n := continuationPrefixLen + copy(buf[continuationPrefixLen:], tweetID)
	mac := hmac.New(sha256.New, key[:])
	mac.Write(buf[:n])
	digest := sha256.Sum256([]byte(rawURL))
	mac.Write(digest[:])
	return base64.RawURLEncoding.EncodeToString(mac.Sum(buf[:n]))
}

func (key *traceContinuations) verify(token, rawURL string, now time.Time) (string, string, string) {
	var buf [continuationPrefixLen + continuationTweetMax + sha256.Size]byte
	encoding := base64.RawURLEncoding.Strict()
	if rawURL == "" || len(token) < encoding.EncodedLen(continuationPrefixLen+1+sha256.Size) || len(token) > encoding.EncodedLen(len(buf)) {
		return "", "", "invalid_format"
	}
	n, err := encoding.Decode(buf[:], []byte(token))
	if err != nil || n <= continuationPrefixLen+sha256.Size {
		return "", "", "invalid_format"
	}
	payload := buf[:n-sha256.Size]
	if expiry := int64(binary.BigEndian.Uint64(payload[:8])); expiry <= now.Unix() || expiry > now.Add(continuationTTL).Unix() {
		return "", "", "expired"
	}
	mac := hmac.New(sha256.New, key[:])
	mac.Write(payload)
	digest := sha256.Sum256([]byte(rawURL))
	mac.Write(digest[:])
	if !hmac.Equal(mac.Sum(nil), buf[n-sha256.Size:n]) {
		return "", "", "invalid_signature"
	}
	return string(payload[8:continuationPrefixLen]), string(payload[continuationPrefixLen:]), ""
}
