package iot

import (
	"crypto/md5" // #nosec G501 -- an id, not a secret; must match fleet's fleet_id_to_uuid
	"encoding/hex"

	"github.com/google/uuid"
)

// safetyEventID turns a readable event key ("SAF-SPD-<vehicle>-<unix>") into
// the UUID safety_events.id takes since fleet migration 0043. The key itself
// was still being inserted, so Postgres refused every speeding and geofence
// alert.
//
// It is the same mapping as fleet's fleet_id_to_uuid(): the same key always
// gives the same id (a retried ingest cannot raise the alert twice), and alerts
// saved before 0043 keep the ids that migration gave them.
func safetyEventID(key string) uuid.UUID {
	sum := md5.Sum([]byte("iag:fleet:" + key)) // #nosec G401
	h := []byte(hex.EncodeToString(sum[:]))
	h[12], h[16] = '3', '8'
	return uuid.MustParse(string(h))
}
