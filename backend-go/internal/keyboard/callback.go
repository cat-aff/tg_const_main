package keyboard

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
)

// Older snapshots use numeric IDs. Preserve the integer text during decoding.
type ID string

func (id *ID) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*id = ID(value)
		return nil
	}
	if string(data) == "null" {
		*id = ""
		return nil
	}
	var value json.Number
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*id = ID(value.String())
	return nil
}

// Field order is part of the Node wire format. A disabled descriptor has
// only a type. Answer indices and empty transition targets must survive.
type Callback struct {
	Type     string `json:"type"`
	BlockID  ID     `json:"blockId,omitempty"`
	ButtonID ID     `json:"buttonId,omitempty"`
	Target   *ID    `json:"target,omitempty"`
	Question *int   `json:"questionIndex,omitempty"`
	Index    *int   `json:"index,omitempty"`
}

var jsEscapes = strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029")

func (a Callback) Key(revision int64) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([2]any{revision, a})
	serialized := jsEscapes.Replace(strings.TrimSuffix(buf.String(), "\n"))
	digest := sha256.Sum256([]byte(serialized))
	return "bb:" + base64.RawURLEncoding.EncodeToString(digest[:])
}
