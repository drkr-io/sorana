package matrix

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"

	"maunium.net/go/mautrix/id"
)

// identities are the LiveKit participant identities a member may hold,
// depending on who issued its token: "user:device" from a legacy JWT
// service's /sfu/get, the MSC4195 hash of user and member ID, and the
// JWT service's hash of user, device and member ID.
func identities(user id.UserID, device id.DeviceID, memberID string) []string {
	return []string{
		string(user) + ":" + string(device),
		hashIdentity(string(user), memberID),
		hashIdentity(string(user), string(device), memberID),
	}
}

// hashIdentity is the unpadded base64 SHA-256 of the JSON array of parts.
func hashIdentity(parts ...string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(parts) // strings always encode
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return base64.RawStdEncoding.EncodeToString(sum[:])
}
