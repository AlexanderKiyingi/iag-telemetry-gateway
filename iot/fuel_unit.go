package iot

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Fuel level units, as stored in fleet iot_devices.fuel_level_unit
// (fleet migration 0077_units_of_measure). Empty means "not set": keep the
// historical behaviour (readings are a percentage).
const (
	FuelUnitPercent = "pct"
	FuelUnitLitres  = "L"
)

// NormalizeFuelUnit maps what a device row holds onto "pct", "L" or "" (unset
// or unrecognised → today's behaviour).
func NormalizeFuelUnit(u string) string {
	switch strings.ToLower(strings.TrimSpace(u)) {
	case "l", "litre", "litres", "liter", "liters":
		return FuelUnitLitres
	case "pct", "%", "percent":
		return FuelUnitPercent
	}
	return ""
}

// How long a cached answer is trusted. The unit is a rarely edited device
// setting, so a few minutes is fine; a missing column is re-checked on the same
// cadence so the gateway picks the column up after fleet migrates without a
// restart.
const fuelUnitTTL = 5 * time.Minute

type fuelUnitCache struct {
	mu         sync.Mutex
	colChecked time.Time
	colPresent bool
	units      map[string]fuelUnitEntry
}

type fuelUnitEntry struct {
	unit string
	at   time.Time
}

const sqlFuelLevelUnitColumn = `
        SELECT EXISTS (
            SELECT 1 FROM information_schema.columns
            WHERE table_schema = ANY (current_schemas(false))
              AND table_name = 'iot_devices'
              AND column_name = 'fuel_level_unit')`

// fuelLevelUnitColumnPresent reports whether iot_devices.fuel_level_unit exists.
// Present is remembered; absent is re-checked after fuelUnitTTL, because fleet
// may be migrated after this service is deployed. A failed check counts as
// absent (and is not cached) so it can never break ingestion or aggregation.
func (s *Store) fuelLevelUnitColumnPresent(ctx context.Context) bool {
	c := &s.fuelUnits
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.colPresent {
		return true
	}
	if !c.colChecked.IsZero() && time.Since(c.colChecked) < fuelUnitTTL {
		return false
	}
	var ok bool
	if err := s.op().QueryRow(ctx, sqlFuelLevelUnitColumn).Scan(&ok); err != nil {
		return false
	}
	c.colChecked = time.Now()
	c.colPresent = ok
	return ok
}

// FuelLevelUnits returns vehicle id → "pct" | "L" for the given vehicles.
// Vehicles whose device has no unit set are absent from the map (callers treat
// that as today's percentage behaviour). It never fails because the column is
// missing: before fleet migration 0077 it returns an empty map and no error.
func (s *Store) FuelLevelUnits(ctx context.Context, vehicleIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(vehicleIDs))
	if len(vehicleIDs) == 0 || !s.fuelLevelUnitColumnPresent(ctx) {
		return out, nil
	}

	c := &s.fuelUnits
	now := time.Now()
	var need []string
	c.mu.Lock()
	if c.units == nil {
		c.units = map[string]fuelUnitEntry{}
	}
	for _, id := range vehicleIDs {
		if e, ok := c.units[id]; ok && now.Sub(e.at) < fuelUnitTTL {
			if e.unit != "" {
				out[id] = e.unit
			}
			continue
		}
		need = append(need, id)
	}
	c.mu.Unlock()
	if len(need) == 0 {
		return out, nil
	}

	// Newest-seen device last so it wins when a vehicle has several.
	rows, err := s.op().Query(ctx, `
        SELECT vehicle_id::text, fuel_level_unit
        FROM iot_devices
        WHERE vehicle_id::text = ANY($1) AND is_active AND fuel_level_unit <> ''
        ORDER BY last_seen NULLS FIRST`, need)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "42703" { // undefined_column: raced a rollback
			c.mu.Lock()
			c.colPresent = false
			c.colChecked = time.Now()
			c.mu.Unlock()
			return out, nil
		}
		return out, err
	}
	defer rows.Close()
	found := map[string]string{}
	for rows.Next() {
		var id, u string
		if err := rows.Scan(&id, &u); err != nil {
			return out, err
		}
		found[id] = NormalizeFuelUnit(u)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	c.mu.Lock()
	for _, id := range need {
		u := found[id] // "" when no device has a unit
		c.units[id] = fuelUnitEntry{unit: u, at: now}
		if u != "" {
			out[id] = u
		}
	}
	c.mu.Unlock()
	return out, nil
}
