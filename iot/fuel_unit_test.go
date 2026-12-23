package iot

import (
	"context"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func fuelPings(day time.Time, levels ...float64) []Ping {
	var out []Ping
	for i, l := range levels {
		out = append(out, Ping{TS: day.Add(time.Duration(i) * time.Minute), SpeedKmh: ptrF(0), FuelLevel: ptrF(l), Ignition: ptrB(false)})
	}
	return out
}

var unitDay = time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC)

// Unset: identical to AggregateDay (percent thresholds and conversion).
func TestFuelUnitUnsetMatchesToday(t *testing.T) {
	p := func() []Ping { return fuelPings(unitDay, 20, 85) }
	a := AggregateDay("V", unitDay, p(), 200)
	b := AggregateDayWithUnit("V", unitDay, p(), 200, "")
	if len(a.FuelEvents) != 1 || len(b.FuelEvents) != 1 || *a.FuelEvents[0].DeltaLitres != *b.FuelEvents[0].DeltaLitres || *b.FuelEvents[0].DeltaLitres != 130 {
		t.Fatalf("unset must equal today: %+v vs %+v", a.FuelEvents, b.FuelEvents)
	}
}

// 'pct' with a known tank converts to litres; with no tank keeps % only.
func TestFuelUnitPercent(t *testing.T) {
	r := AggregateDayWithUnit("V", unitDay, fuelPings(unitDay, 20, 85), 200, "pct")
	if len(r.FuelEvents) != 1 || r.FuelEvents[0].DeltaPct != 65 || *r.FuelEvents[0].DeltaLitres != 130 {
		t.Fatalf("pct+tank: %+v", r.FuelEvents)
	}
	r = AggregateDayWithUnit("V", unitDay, fuelPings(unitDay, 20, 85), 0, "pct")
	if len(r.FuelEvents) != 1 || r.FuelEvents[0].DeltaPct != 65 || r.FuelEvents[0].DeltaLitres != nil {
		t.Fatalf("pct, no tank: %+v", r.FuelEvents)
	}
}

// 'L': readings are litres, thresholds are litres, no tank needed for litres.
func TestFuelUnitLitres(t *testing.T) {
	// 60 L -> 180 L is a 120 L refuel; in percent terms the same numbers would
	// be a 120-point jump, so this also proves we do not treat them as %.
	r := AggregateDayWithUnit("V", unitDay, fuelPings(unitDay, 60, 180), 200, "L")
	if len(r.FuelEvents) != 1 {
		t.Fatalf("events: %+v", r.FuelEvents)
	}
	ev := r.FuelEvents[0]
	if ev.Kind != "refuel" || *ev.DeltaLitres != 120 || math.Abs(ev.DeltaPct-60) > 1e-9 || math.Abs(ev.AfterPct-90) > 1e-9 {
		t.Fatalf("L + tank: %+v", ev)
	}
	// 8 L rise: below 10 L litres threshold, but would be a refuel as 8%.
	if r := AggregateDayWithUnit("V", unitDay, fuelPings(unitDay, 100, 108), 200, "L"); len(r.FuelEvents) != 0 {
		t.Fatalf("8 L is under the litres threshold: %+v", r.FuelEvents)
	}
	if r := AggregateDayWithUnit("V", unitDay, fuelPings(unitDay, 100, 108), 200, ""); len(r.FuelEvents) != 1 {
		t.Fatalf("8 as percent is a refuel today")
	}
	// No tank: litres still used directly, percentages not invented.
	r = AggregateDayWithUnit("V", unitDay, fuelPings(unitDay, 100, 90, 70), 0, "L")
	if len(r.FuelEvents) != 2 || *r.FuelEvents[0].DeltaLitres != -10 || r.FuelEvents[0].DeltaPct != 0 || r.FuelEvents[0].Notes == "" {
		t.Fatalf("L, no tank: %+v", r.FuelEvents)
	}
	if r.Summary.FuelUsedLitres == nil || *r.Summary.FuelUsedLitres != 30 {
		t.Fatalf("fuel used should be 30 L: %v", r.Summary.FuelUsedLitres)
	}
}

func TestNormalizeFuelUnit(t *testing.T) {
	for in, want := range map[string]string{"L": "L", "l": "L", "pct": "pct", "%": "pct", "": "", "gal": ""} {
		if got := NormalizeFuelUnit(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// ── DB: column present / missing ──

func unitTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Own tables in a throwaway schema pinned to the connection's search_path, so
// it neither needs nor disturbs fleet's real tables.
func unitSchema(t *testing.T, pool *pgxpool.Pool, withColumn bool) *Store {
	t.Helper()
	ctx := context.Background()
	cfg := pool.Config().Copy()
	schema := "fu_missing"
	if withColumn {
		schema = "fu_present"
	}
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE; CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	p2, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p2.Close)
	col := ""
	if withColumn {
		col = `, fuel_level_unit TEXT NOT NULL DEFAULT ''`
	}
	if _, err := p2.Exec(ctx, `CREATE TABLE iot_devices (id BIGSERIAL PRIMARY KEY, vehicle_id uuid, is_active boolean DEFAULT true, last_seen timestamptz`+col+`)`); err != nil {
		t.Fatal(err)
	}
	return NewStore(p2)
}

const (
	vL   = "11111111-1111-1111-1111-111111111111"
	vPct = "22222222-2222-2222-2222-222222222222"
	vNo  = "33333333-3333-3333-3333-333333333333"
)

func TestIntegration_FuelLevelUnitsColumnPresent(t *testing.T) {
	s := unitSchema(t, unitTestPool(t), true)
	ctx := context.Background()
	if _, err := s.op().Exec(ctx, `INSERT INTO iot_devices (vehicle_id, fuel_level_unit) VALUES ($1,'L'),($2,'pct'),($3,'')`, vL, vPct, vNo); err != nil {
		t.Fatal(err)
	}
	got, err := s.FuelLevelUnits(ctx, []string{vL, vPct, vNo})
	if err != nil || len(got) != 2 || got[vL] != "L" || got[vPct] != "pct" {
		t.Fatalf("got %v err %v", got, err)
	}
	// Cached: a change inside the TTL is not seen; after expiry it is.
	s.op().Exec(ctx, `UPDATE iot_devices SET fuel_level_unit='pct' WHERE vehicle_id=$1`, vL)
	if got, _ := s.FuelLevelUnits(ctx, []string{vL}); got[vL] != "L" {
		t.Fatalf("expected cached L, got %v", got)
	}
	s.fuelUnits.mu.Lock()
	for k, e := range s.fuelUnits.units {
		e.at = time.Now().Add(-2 * fuelUnitTTL)
		s.fuelUnits.units[k] = e
	}
	s.fuelUnits.mu.Unlock()
	if got, _ := s.FuelLevelUnits(ctx, []string{vL}); got[vL] != "pct" {
		t.Fatalf("expected refreshed pct, got %v", got)
	}
}

// Fleet's migration has not run yet: no error, no units, ingestion unaffected.
func TestIntegration_FuelLevelUnitsColumnMissing(t *testing.T) {
	s := unitSchema(t, unitTestPool(t), false)
	ctx := context.Background()
	s.op().Exec(ctx, `INSERT INTO iot_devices (vehicle_id) VALUES ($1)`, vL)
	got, err := s.FuelLevelUnits(ctx, []string{vL})
	if err != nil || len(got) != 0 {
		t.Fatalf("missing column must be a quiet no-op: %v %v", got, err)
	}
	// Column appears later (fleet migrates): picked up after the recheck TTL.
	s.op().Exec(ctx, `ALTER TABLE iot_devices ADD COLUMN fuel_level_unit TEXT NOT NULL DEFAULT ''; UPDATE iot_devices SET fuel_level_unit='L'`)
	if got, _ := s.FuelLevelUnits(ctx, []string{vL}); len(got) != 0 {
		t.Fatalf("absence is cached within the TTL: %v", got)
	}
	s.fuelUnits.mu.Lock()
	s.fuelUnits.colChecked = time.Now().Add(-2 * fuelUnitTTL)
	s.fuelUnits.mu.Unlock()
	if got, _ := s.FuelLevelUnits(ctx, []string{vL}); got[vL] != "L" {
		t.Fatalf("expected L after recheck: %v", got)
	}
}
