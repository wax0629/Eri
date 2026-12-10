package store

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
)

// Resource ID prefixes shared across core tables and reusable by extensions via NewID.
const (
	IDPrefixProject = "prj"
	IDPrefixSession = "ses"
	IDPrefixRun     = "run"
	IDPrefixMessage = "msg"
	IDPrefixAction  = "act"
	IDPrefixEvent   = "evt"

	objectIDByteLen = 12
	objectIDHexLen  = objectIDByteLen * 2
)

var (
	objectIDProcessRand [5]byte
	objectIDCounter     atomic.Uint32
)

func init() {
	var seed [8]byte
	if _, err := rand.Read(seed[:]); err != nil {
		panic("store: failed to seed ObjectID generator: " + err.Error())
	}
	copy(objectIDProcessRand[:], seed[0:5])
	objectIDCounter.Store(uint32(seed[5])<<16 | uint32(seed[6])<<8 | uint32(seed[7]))
}

// NewID generates a time-ordered resource ID formatted as "<prefix>_<24-lowercase-hex ObjectID>".
func NewID(prefix string) (string, error) {
	if !isValidIDPrefix(prefix) {
		return "", fmt.Errorf("%w: invalid id prefix %q", ErrInvalidInput, prefix)
	}
	return newObjectID(prefix), nil
}

// NewProjectID generates a new project resource ID ("prj_<24hex>").
func NewProjectID() string { return newObjectID(IDPrefixProject) }

// NewSessionID generates a new session resource ID ("ses_<24hex>").
func NewSessionID() string { return newObjectID(IDPrefixSession) }

// NewRunID generates a new run resource ID ("run_<24hex>").
func NewRunID() string { return newObjectID(IDPrefixRun) }

// NewMessageID generates a new message resource ID ("msg_<24hex>").
func NewMessageID() string { return newObjectID(IDPrefixMessage) }

// NewActionID generates a new action resource ID ("act_<24hex>").
func NewActionID() string { return newObjectID(IDPrefixAction) }

// NewEventID generates a new event_inbox resource ID ("evt_<24hex>").
func NewEventID() string { return newObjectID(IDPrefixEvent) }

// ValidateID enforces the strict "<prefix>_<24-lowercase-hex>" format for internal resource IDs.
func ValidateID(id, prefix string) error {
	if !isValidIDPrefix(prefix) {
		return fmt.Errorf("%w: invalid id prefix %q", ErrInvalidInput, prefix)
	}
	wantLen := len(prefix) + 1 + objectIDHexLen
	if len(id) != wantLen || !strings.HasPrefix(id, prefix+"_") {
		return fmt.Errorf("%w: invalid %s id %q", ErrInvalidInput, prefix, id)
	}
	for i := len(prefix) + 1; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("%w: invalid %s id %q", ErrInvalidInput, prefix, id)
		}
	}
	return nil
}

func resolveID(id, prefix string) (string, error) {
	if id == "" {
		return newObjectID(prefix), nil
	}
	if err := ValidateID(id, prefix); err != nil {
		return "", err
	}
	return id, nil
}

func newObjectID(prefix string) string {
	var raw [objectIDByteLen]byte
	sec := nowUTC().Unix()
	if sec < 0 {
		sec = 0
	}
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(sec))
	copy(raw[0:4], ts[4:8])
	copy(raw[4:9], objectIDProcessRand[:])
	var ctr [4]byte
	binary.BigEndian.PutUint32(ctr[:], objectIDCounter.Add(1))
	copy(raw[9:12], ctr[1:4])
	return prefix + "_" + hex.EncodeToString(raw[:])
}

func isValidIDPrefix(prefix string) bool {
	if len(prefix) < 2 || len(prefix) > 16 {
		return false
	}
	if prefix[0] < 'a' || prefix[0] > 'z' {
		return false
	}
	for i := 1; i < len(prefix); i++ {
		c := prefix[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
