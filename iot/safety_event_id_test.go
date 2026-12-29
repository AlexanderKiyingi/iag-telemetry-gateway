package iot

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The expected value is what fleet's fleet_id_to_uuid('SAF-SPD-v1-1700000000')
// returns; the two must stay the same function.
func TestSafetyEventIDIsAStableUUID(t *testing.T) {
	a, b := safetyEventID("SAF-SPD-v1-1700000000"), safetyEventID("SAF-SPD-v1-1700000000")
	if a != b {
		t.Fatalf("same key gave %s and %s", a, b)
	}
	if got, want := a.String(), "1cceb4bc-cce9-3955-8ca5-bcef524d4e73"; got != want {
		t.Fatalf("id = %s, fleet's function gives %s", got, want)
	}
	if safetyEventID("SAF-SPD-v1-1700000001") == a {
		t.Fatal("two breaches share an id")
	}
}

// Runs against a database with fleet's migrations applied:
//
//	TEST_DATABASE_URL=postgres://... go test ./iot/... -run Integration_SafetyAlerts
func TestIntegration_SafetyAlertsAreSaved(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	vehicle := uuid.NewString()
	seedDeviceAndVehicle(t, pool, "SAF-"+vehicle[:8], vehicle)
	s := NewStore(pool)
	alerts := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM safety_events WHERE vehicle_id = $1::uuid`, vehicle).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	speed, start := 120.0, time.Now().UTC().Truncate(time.Second)
	cfg := OverspeedConfig{DefaultLimitKmh: 80, MinBreachDuration: 30 * time.Second}
	for _, after := range []time.Duration{0, time.Minute, 2 * time.Minute} {
		p := Ping{VehicleID: vehicle, SpeedKmh: &speed, Lat: 0.3, Lng: 32.5, TS: start.Add(after)}
		if err := s.ApplyOverspeed(ctx, p, cfg); err != nil {
			t.Fatalf("overspeed after %s: %v", after, err)
		}
	}
	if n := alerts(); n != 1 {
		t.Fatalf("speeding alerts saved = %d, want 1", n)
	}

	for i, inside := range []bool{true, false} {
		tr := GeofenceTransition{POIName: "Yard", Entered: inside, Rule: RuleStayInside,
			Ping: Ping{VehicleID: vehicle, Lat: 0.3, Lng: 32.5, TS: start.Add(time.Duration(i) * time.Minute)}}
		if err := s.ApplyGeofenceTransitions(ctx, []GeofenceTransition{tr}); err != nil {
			t.Fatalf("geofence inside=%v: %v", inside, err)
		}
	}
	if n := alerts(); n != 2 {
		t.Fatalf("alerts after leaving the permitted area = %d, want 2", n)
	}
}
