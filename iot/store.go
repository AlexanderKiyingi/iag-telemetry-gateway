package iot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrDeviceNotFound = errors.New("device not found")
	ErrInvalidAPIKey  = errors.New("invalid device api key")
	ErrInactiveDevice = errors.New("device inactive")
)

// Store holds Postgres pools for fleet telemetry and operational registry data.
// When telemetry is nil, all queries use operational (single-DB dev mode).
type Store struct {
	operational *pgxpool.Pool
	telemetry   *pgxpool.Pool
	fuelUnits   fuelUnitCache
}

// NewStore wires one pool for both operational and telemetry tables (local dev).
func NewStore(pool *pgxpool.Pool) *Store {
	return NewSplitStore(pool, nil)
}

// NewSplitStore separates registry/hot-state (operational) from time-series (telemetry).
func NewSplitStore(operational, telemetry *pgxpool.Pool) *Store {
	if operational == nil {
		operational = telemetry
	}
	return &Store{operational: operational, telemetry: telemetry}
}

func (s *Store) op() *pgxpool.Pool { return s.operational }

func (s *Store) tel() *pgxpool.Pool {
	if s.telemetry != nil {
		return s.telemetry
	}
	return s.operational
}

// ─────────────────────────────── Devices ────────────────────────────────

type CreateDeviceInput struct {
	Serial    string
	Label     string
	VehicleID string
	IssueKey  bool // when true, a fresh API key is generated; the plaintext is returned once
	// Model keys the status-word bit map and the immobilise command encoder. It
	// had no writer at all until now, so it stayed empty however a device was
	// provisioned and both features were unreachable.
	Model string
	// DeviceType and Brand are validated against the hardware catalogue before
	// they reach here, so a stored brand always names something the platform
	// either decodes or has explicitly recorded as undecodable ("Other").
	DeviceType string
	Brand      string
	// Fuel sensor mapping. Nil means "pick a sensible default": Teltonika CAN
	// percent (IO 89) for brand Teltonika / unset brand; fuelIoId=0 (disabled)
	// for every other brand so SeeWorld/HQ units do not inherit a Teltonika IO map.
	FuelIOID   *uint16
	FuelScale  *float64
	FuelOffset *float64
}

type CreatedDevice struct {
	Device
	APIKeyPlaintext string `json:"apiKey,omitempty"`
}

// deviceCols is the one column list every device read uses, and scanDevice
// is the one place that maps it onto the struct.
//
// They exist because the list had been copy-pasted into five queries and had
// already drifted: only FindBySerial selected model and protocol, so a device
// loaded by list, get, or API-key auth reported an empty model however it was
// provisioned. That silently disabled the per-model status-word decoding and
// made EncodeCommand refuse every immobilise, while the operator UI showed a
// permanently blank Model column with no way to tell it was a read bug rather
// than unset data. Adding the fuel columns to five separate lists would have
// been the same mistake a second time.
const deviceCols = `id, serial, COALESCE(label,''), COALESCE(vehicle_id::text,''),
               api_key_hash IS NOT NULL, is_active, last_seen, COALESCE(last_ip,''), created_at,
               COALESCE(model,''), COALESCE(protocol,''),
               COALESCE(device_type,''), COALESCE(brand,''),
               fuel_io_id, fuel_scale, fuel_offset`

// deviceScanner is satisfied by both pgx.Row and pgx.Rows.
type deviceScanner interface {
	Scan(dest ...any) error
}

func scanDevice(row deviceScanner) (Device, error) {
	var d Device
	err := row.Scan(
		&d.ID, &d.Serial, &d.Label, &d.VehicleID,
		&d.HasAPIKey, &d.IsActive, &d.LastSeen, &d.LastIP, &d.CreatedAt,
		&d.Model, &d.Protocol,
		&d.DeviceType, &d.Brand,
		&d.FuelIOID, &d.FuelScale, &d.FuelOffset,
	)
	return d, err
}

// createDeviceSQL is package-level so store_sql_test.go can assert the ::uuid
// cast is still there without needing a database — CI for this repo runs
// `go test ./...` with no Postgres, so the integration tests skip and a typing
// bug like the one this cast fixes reaches production untested.
const createDeviceSQL = `
        INSERT INTO iot_devices (serial, label, vehicle_id, api_key_hash, model,
                                 device_type, brand,
                                 fuel_io_id, fuel_scale, fuel_offset)
        VALUES ($1, NULLIF($2, ''), NULLIF($3, '')::uuid, NULLIF($4, ''), NULLIF($5, ''),
                COALESCE($9, ''), COALESCE($10, ''),
                COALESCE(NULLIF($6, -1), 89),
                COALESCE(NULLIF($7, 0::double precision), 0.1),
                $8)
        RETURNING `

func (s *Store) CreateDevice(ctx context.Context, in CreateDeviceInput) (*CreatedDevice, error) {
	var keyHash, plaintext string
	if in.IssueKey {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		plaintext = base64.RawURLEncoding.EncodeToString(buf)
		keyHash = hashAPIKey(plaintext)
	}
	// The fuel columns go through NULLIF/COALESCE rather than straight through:
	// a caller that omits them sends zeros, and a zero scale violates the CHECK
	// added in migration 0047. Omitted has to mean "keep the column default",
	// not "set it to zero".
	//
	// vehicle_id needs the ::uuid, and it is not decoration. Fleet migration
	// 0043 retyped iot_devices.vehicle_id from TEXT to uuid, and comparing a
	// parameter with the text literal '' pins that parameter's type to text —
	// so NULLIF($3, '') is a TEXT expression being assigned to a uuid column,
	// which Postgres rejects outright:
	//
	//   column "vehicle_id" is of type uuid but expression is of type text
	//   (SQLSTATE 42804)
	//
	// Registering any IoT device failed on this. It is the same 0043 fallout as
	// the COALESCE(uuid, '') breakages fixed in the fleet service; this repo was
	// never swept for it, and it has three of them (here, UpdateDevice, and
	// device_commands). Reads are fine — they cast the COLUMN to text, which is
	// the correct direction.
	q := createDeviceSQL + deviceCols
	fuelIO := -1 // sentinel → SQL default 89 (Teltonika CAN)
	if in.FuelIOID != nil {
		fuelIO = int(*in.FuelIOID)
	} else if in.Brand != "" && !strings.EqualFold(in.Brand, "Teltonika") {
		// SeeWorld, SinoTrack, Other, … — no CAN fuel IO on the tracker itself.
		fuelIO = 0
	}
	var fuelScale, fuelOffset float64
	if in.FuelScale != nil {
		fuelScale = *in.FuelScale
	}
	if in.FuelOffset != nil {
		fuelOffset = *in.FuelOffset
	}
	d, err := scanDevice(s.op().QueryRow(ctx, q,
		in.Serial, in.Label, in.VehicleID, keyHash, in.Model,
		fuelIO, fuelScale, fuelOffset,
		in.DeviceType, in.Brand))
	if err != nil {
		return nil, err
	}
	return &CreatedDevice{Device: d, APIKeyPlaintext: plaintext}, nil
}

func (s *Store) ListDevices(ctx context.Context) ([]Device, error) {
	q := `SELECT ` + deviceCols + ` FROM iot_devices ORDER BY created_at DESC`
	rows, err := s.op().Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) GetDevice(ctx context.Context, id int64) (*Device, error) {
	q := `SELECT ` + deviceCols + ` FROM iot_devices WHERE id = $1`
	d, err := scanDevice(s.op().QueryRow(ctx, q, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	return &d, err
}

// FindBySerial is what the TCP gateway uses to authenticate an incoming
// connection by IMEI. Returns ErrDeviceNotFound if the serial is unknown,
// ErrInactiveDevice if the device is registered but disabled.
func (s *Store) FindBySerial(ctx context.Context, serial string) (*Device, error) {
	q := `SELECT ` + deviceCols + ` FROM iot_devices WHERE serial = $1`
	d, err := scanDevice(s.op().QueryRow(ctx, q, serial))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	if err != nil {
		return nil, err
	}
	if !d.IsActive {
		return nil, ErrInactiveDevice
	}
	return &d, nil
}

// AuthenticateAPIKey resolves a device by the plaintext API key supplied in
// the HTTP Authorization header. Constant-time compare via the index lookup
// on api_key_hash; we hash the supplied key and look it up directly.
func (s *Store) AuthenticateAPIKey(ctx context.Context, plaintext string) (*Device, error) {
	if plaintext == "" {
		return nil, ErrInvalidAPIKey
	}
	digest := hashAPIKey(plaintext)
	q := `SELECT ` + deviceCols + ` FROM iot_devices WHERE api_key_hash = $1`
	d, err := scanDevice(s.op().QueryRow(ctx, q, digest))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidAPIKey
	}
	if err != nil {
		return nil, err
	}
	if !d.IsActive {
		return nil, ErrInactiveDevice
	}
	return &d, nil
}

type UpdateDeviceInput struct {
	// Nil pointer = leave column unchanged (PATCH semantics).
	// VehicleID non-nil: set vehicle_id to the string, or NULL when *VehicleID == "".
	Label     *string
	VehicleID *string
	IsActive  *bool
	// Model is settable after the fact on purpose: the usual way it becomes
	// known is someone reading it off the unit during a fitment, which is after
	// the device row was created from a packing list.
	Model *string
	// DeviceType and Brand are correctable for the same reason Model is: the
	// row is often created from a packing list and the hardware identified
	// later, at fitment.
	DeviceType *string
	Brand      *string
	// Fuel sensor mapping (migration 0047). Calibrating a probe is inherently an
	// edit — the scale is measured against a known tank level once the sensor is
	// in the vehicle, not known when the device is registered.
	FuelIOID   *uint16
	FuelScale  *float64
	FuelOffset *float64
}

// updateDeviceSQL — see createDeviceSQL for why this is package-level.
const updateDeviceSQL = `
        UPDATE iot_devices SET
            label       = CASE WHEN $2  THEN $3::text  ELSE label END,
            vehicle_id  = CASE WHEN $4  THEN NULLIF($5::text, '')::uuid ELSE vehicle_id END,
            is_active   = CASE WHEN $6  THEN $7::bool  ELSE is_active END,
            model       = CASE WHEN $8  THEN $9::text  ELSE model END,
            fuel_io_id  = CASE WHEN $10 THEN $11::int  ELSE fuel_io_id END,
            fuel_scale  = CASE WHEN $12 THEN $13::double precision ELSE fuel_scale END,
            fuel_offset = CASE WHEN $14 THEN $15::double precision ELSE fuel_offset END,
            device_type = CASE WHEN $16 THEN $17::text ELSE device_type END,
            brand       = CASE WHEN $18 THEN $19::text ELSE brand END
        WHERE id = $1
        RETURNING `

func (s *Store) UpdateDevice(ctx context.Context, id int64, in UpdateDeviceInput) (*Device, error) {
	labelSet := in.Label != nil
	labelVal := ""
	if in.Label != nil {
		labelVal = *in.Label
	}
	vehicleSet := in.VehicleID != nil
	vehicleVal := ""
	if in.VehicleID != nil {
		vehicleVal = *in.VehicleID
	}
	activeSet := in.IsActive != nil
	activeVal := false
	if in.IsActive != nil {
		activeVal = *in.IsActive
	}
	modelSet := in.Model != nil
	modelVal := ""
	if in.Model != nil {
		modelVal = *in.Model
	}
	typeSet := in.DeviceType != nil
	typeVal := ""
	if in.DeviceType != nil {
		typeVal = *in.DeviceType
	}
	brandSet := in.Brand != nil
	brandVal := ""
	if in.Brand != nil {
		brandVal = *in.Brand
	}
	fuelIOSet := in.FuelIOID != nil
	fuelIOVal := 0
	if in.FuelIOID != nil {
		fuelIOVal = int(*in.FuelIOID)
	}
	fuelScaleSet := in.FuelScale != nil
	fuelScaleVal := 0.0
	if in.FuelScale != nil {
		fuelScaleVal = *in.FuelScale
	}
	fuelOffsetSet := in.FuelOffset != nil
	fuelOffsetVal := 0.0
	if in.FuelOffset != nil {
		fuelOffsetVal = *in.FuelOffset
	}
	q := updateDeviceSQL + deviceCols
	d, err := scanDevice(s.op().QueryRow(ctx, q, id,
		labelSet, labelVal,
		vehicleSet, vehicleVal,
		activeSet, activeVal,
		modelSet, modelVal,
		fuelIOSet, fuelIOVal,
		fuelScaleSet, fuelScaleVal,
		fuelOffsetSet, fuelOffsetVal,
		typeSet, typeVal,
		brandSet, brandVal))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	return &d, err
}

func (s *Store) DeleteDevice(ctx context.Context, id int64) error {
	tag, err := s.op().Exec(ctx, `DELETE FROM iot_devices WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrDeviceNotFound
	}
	return nil
}

// RotateAPIKey issues a fresh plaintext key and updates the stored digest.
// The plaintext is shown to the caller exactly once.
func (s *Store) RotateAPIKey(ctx context.Context, id int64) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	plaintext := base64.RawURLEncoding.EncodeToString(buf)
	tag, err := s.op().Exec(ctx,
		`UPDATE iot_devices SET api_key_hash = $1 WHERE id = $2`,
		hashAPIKey(plaintext), id)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "", ErrDeviceNotFound
	}
	return plaintext, nil
}

// MarkSeenInterval is how stale iot_devices.last_seen is allowed to get.
//
// This UPDATE used to run on every ping. A tracker reporting every ten seconds
// therefore rewrote its own registry row 8,640 times a day, for a column whose
// only job is answering "when did we last hear from this unit" — a question
// nobody asks to the second. Those writes are pure dead-tuple production on a
// small, frequently-read table, and they were competing with user traffic on
// the one shared Postgres.
//
// A minute is well inside the resolution any operator uses to decide a unit has
// gone quiet (the stale-vehicle job works in tens of minutes), and it cuts the
// write rate by ~60x.
const MarkSeenInterval = time.Minute

// MarkSeen records that a device is alive, at most once per MarkSeenInterval.
//
// The throttle is in SQL, not in process memory, so it holds across gateway
// restarts and across replicas — an in-memory last-written map would let every
// instance write once per interval each, and would forget on deploy.
func (s *Store) MarkSeen(ctx context.Context, deviceID int64, ip string) error {
	_, err := s.op().Exec(ctx, `
		UPDATE iot_devices
		   SET last_seen = NOW(), last_ip = NULLIF($2, '')
		 WHERE id = $1
		   AND (last_seen IS NULL
		        OR last_seen < NOW() - $3::interval
		        OR last_ip IS DISTINCT FROM NULLIF($2, ''))`,
		deviceID, ip, MarkSeenInterval.String(),
	)
	return err
}

// RecordStatusWord accumulates one distinct (device, frame type, status word)
// observation.
//
// The status/alarm bitfield is the only route to ACC and alarm state on
// HQ-protocol hardware, and its layout varies by firmware — so it has to be
// derived by correlating observed words against known physical state rather
// than read from a datasheet. This is what makes that possible.
//
// It is deliberately called for frames the gateway SKIPS as well as ones it
// ingests. Power-cut and tamper alarms routinely arrive with no usable fix, so
// the frames carrying the most interesting bits are exactly the ones that never
// become a ping. Storing only the distinct set (with a count) keeps this bounded
// by the device's real state space instead of growing per frame.
func (s *Store) RecordStatusWord(ctx context.Context, deviceID int64, frameType, statusWord, sampleFrame string, hadFix bool) error {
	if deviceID == 0 || statusWord == "" {
		return nil
	}
	if frameType == "" {
		frameType = "?"
	}
	// Bound the stored sample: a frame is well under 200 bytes, but a garbage
	// stream should not be able to widen the row.
	if len(sampleFrame) > 512 {
		sampleFrame = sampleFrame[:512]
	}
	_, err := s.op().Exec(ctx, `
		INSERT INTO iot_status_observations
		       (device_id, frame_type, status_word, observations, had_fix, sample_frame)
		VALUES ($1, $2, $3, 1, $4, $5)
		ON CONFLICT (device_id, frame_type, status_word) DO UPDATE
		   SET observations = iot_status_observations.observations + 1,
		       last_seen    = NOW(),
		       -- Latch had_fix: one frame with a fix is enough to tell us this
		       -- word can accompany a position, which is what distinguishes a
		       -- state bit from an alarm-only frame.
		       had_fix      = iot_status_observations.had_fix OR EXCLUDED.had_fix
	`, deviceID, frameType, statusWord, hadFix, sampleFrame)
	return err
}

// SetDeviceProtocol records the wire protocol a device was last seen speaking.
// Cheap to keep current and the fastest way to answer "why is this unit not
// reporting" — a unit dialling the wrong listener shows expectedProtocol vs
// observed protocol disagreement in the device admin UI.
func (s *Store) SetDeviceProtocol(ctx context.Context, deviceID int64, protocol string) error {
	if deviceID == 0 || protocol == "" {
		return nil
	}
	_, err := s.op().Exec(ctx,
		`UPDATE iot_devices SET protocol = $2 WHERE id = $1 AND protocol IS DISTINCT FROM $2`,
		deviceID, protocol,
	)
	return err
}

// ──────────────────────────────── Pings ────────────────────────────────

// InsertPings persists a batch. Duplicate (vehicle_id, ts) rows are skipped
// when migration 0015 unique index is present.
func (s *Store) InsertPings(ctx context.Context, pings []Ping) (int, error) {
	if len(pings) == 0 {
		return 0, nil
	}
	batch := &pgx.Batch{}
	for _, p := range pings {
		raw := p.Raw
		if len(raw) == 0 {
			raw = json.RawMessage(`{}`)
		}
		batch.Queue(sqlInsertPing,
			p.VehicleID, p.DeviceID, p.TS, p.Lat, p.Lng,
			p.Altitude, p.Heading, p.SpeedKmh, p.Satellites,
			p.Odo, p.FuelLevel, p.Ignition, p.EventID, raw,
		)
	}
	br := s.tel().SendBatch(ctx, batch)
	defer br.Close()
	inserted := 0
	for range pings {
		tag, err := br.Exec()
		if err != nil {
			return inserted, fmt.Errorf("insert ping: %w", err)
		}
		inserted += int(tag.RowsAffected())
	}
	return inserted, nil
}

// ListDailySummaries returns telemetry_daily rows for one vehicle in [from, to] (UTC dates).
func (s *Store) ListDailySummaries(ctx context.Context, vehicleID string, from, to time.Time) ([]DailySummary, error) {
	rows, err := s.tel().Query(ctx, sqlListDaily, vehicleID, from.UTC(), to.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailySummary
	for rows.Next() {
		var sum DailySummary
		if err := rows.Scan(
			&sum.VehicleID, &sum.Day, &sum.PingCount, &sum.DistanceKm,
			&sum.MaxSpeedKmh, &sum.AvgSpeedKmh, &sum.FuelUsedLitres,
			&sum.MovingMinutes, &sum.IdleMinutes, &sum.FirstPing, &sum.LastPing,
		); err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, rows.Err()
}

// LatestPing returns the most recent ping for a vehicle, or nil if none.
func (s *Store) LatestPing(ctx context.Context, vehicleID string) (*Ping, error) {
	row := s.tel().QueryRow(ctx, sqlLatestPing, vehicleID)
	p, err := scanPing(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// Track returns pings for a vehicle in [from, to], oldest first, capped at
// limit (default 5000). When after is non-nil, only pings with ts > after are returned (cursor pagination).
func (s *Store) Track(ctx context.Context, vehicleID string, from, to time.Time, limit int, after *time.Time) ([]Ping, error) {
	maxRows := MaxTrackRowLimit()
	if limit <= 0 {
		limit = 5000
	}
	if limit > maxRows {
		limit = maxRows
	}
	var rows pgx.Rows
	var err error
	if after != nil && !after.IsZero() {
		rows, err = s.tel().Query(ctx, sqlTrackPingsAfter, vehicleID, *after, from, to, limit)
	} else {
		rows, err = s.tel().Query(ctx, sqlTrackPings, vehicleID, from, to, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ping
	for rows.Next() {
		p, err := scanPing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// PingsForDay loads every ping for one (vehicle, day) UTC, oldest first.
// Used by cmd/telemetry-aggregate. Returns lat/lng/speed/fuel/ignition only —
// the aggregator doesn't read raw, altitude, etc.
func (s *Store) PingsForDay(ctx context.Context, vehicleID string, day time.Time) ([]Ping, error) {
	start := day.UTC().Truncate(24 * time.Hour)
	end := start.Add(24 * time.Hour)
	rows, err := s.tel().Query(ctx, sqlPingsForDay, vehicleID, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ping
	for rows.Next() {
		var p Ping
		p.VehicleID = vehicleID
		if err := rows.Scan(&p.TS, &p.Lat, &p.Lng, &p.SpeedKmh, &p.FuelLevel, &p.Ignition); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DistinctVehicleDays returns every (vehicle_id, day) pair that has at least
// one ping in [from, to). Days are returned at UTC midnight. Used to drive
// the aggregator without scanning vehicles that have no telemetry.
func (s *Store) DistinctVehicleDays(ctx context.Context, from, to time.Time) ([]struct {
	VehicleID string
	Day       time.Time
}, error) {
	rows, err := s.tel().Query(ctx, sqlDistinctVehicleDays, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []struct {
		VehicleID string
		Day       time.Time
	}
	for rows.Next() {
		var v struct {
			VehicleID string
			Day       time.Time
		}
		if err := rows.Scan(&v.VehicleID, &v.Day); err != nil {
			return nil, err
		}
		v.Day = v.Day.UTC()
		out = append(out, v)
	}
	return out, rows.Err()
}

// UpsertDaily inserts or replaces one telemetry_daily row. Idempotent — the
// aggregator can re-run the same day without producing duplicates.
func (s *Store) UpsertDaily(ctx context.Context, sum DailySummary) error {
	const q = `
        INSERT INTO telemetry_daily (
            vehicle_id, day, ping_count, distance_km, max_speed_kmh, avg_speed_kmh,
            fuel_used_litres, moving_minutes, idle_minutes, first_ping, last_ping)
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
        ON CONFLICT (vehicle_id, day) DO UPDATE SET
            ping_count       = EXCLUDED.ping_count,
            distance_km      = EXCLUDED.distance_km,
            max_speed_kmh    = EXCLUDED.max_speed_kmh,
            avg_speed_kmh    = EXCLUDED.avg_speed_kmh,
            fuel_used_litres = EXCLUDED.fuel_used_litres,
            moving_minutes   = EXCLUDED.moving_minutes,
            idle_minutes     = EXCLUDED.idle_minutes,
            first_ping       = EXCLUDED.first_ping,
            last_ping        = EXCLUDED.last_ping`
	_, err := s.tel().Exec(ctx, q,
		sum.VehicleID, sum.Day, sum.PingCount, sum.DistanceKm,
		sum.MaxSpeedKmh, sum.AvgSpeedKmh, sum.FuelUsedLitres,
		sum.MovingMinutes, sum.IdleMinutes, sum.FirstPing, sum.LastPing,
	)
	return err
}

// VehicleTankCapacities returns id → tank_capacity_litres for the given
// set of vehicle ids. Vehicles without a recorded capacity are absent
// from the map. Used by the aggregator to convert fuel_level (%) to litres.
func (s *Store) VehicleTankCapacities(ctx context.Context, vehicleIDs []string) (map[string]int, error) {
	if len(vehicleIDs) == 0 {
		return map[string]int{}, nil
	}
	const q = `
        SELECT id, tank_capacity_litres
        FROM vehicles
        WHERE id = ANY($1) AND tank_capacity_litres IS NOT NULL`
	rows, err := s.op().Query(ctx, q, vehicleIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int, len(vehicleIDs))
	for rows.Next() {
		var id string
		var cap int
		if err := rows.Scan(&id, &cap); err != nil {
			return nil, err
		}
		out[id] = cap
	}
	return out, rows.Err()
}

// InsertFuelEvents persists a batch. Conflicts on (vehicle_id, ts, kind)
// are ignored — re-running the aggregator over the same day produces the
// same events and we treat them as duplicates.
func (s *Store) InsertFuelEvents(ctx context.Context, events []FuelEvent) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	tx, err := s.tel().Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	const q = `
        INSERT INTO fuel_events (
            vehicle_id, kind, ts, delta_pct, delta_litres,
            before_pct, after_pct, odo, speed_kmh, ignition,
            confidence, notes)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
        ON CONFLICT (vehicle_id, ts, kind) DO NOTHING`
	written := 0
	for _, ev := range events {
		tag, err := tx.Exec(ctx, q,
			ev.VehicleID, ev.Kind, ev.TS, ev.DeltaPct, ev.DeltaLitres,
			ev.BeforePct, ev.AfterPct, ev.Odo, ev.SpeedKmh, ev.Ignition,
			ev.Confidence, ev.Notes,
		)
		if err != nil {
			return written, err
		}
		written += int(tag.RowsAffected())
	}
	if err := tx.Commit(ctx); err != nil {
		return written, err
	}
	return written, nil
}

// FuelHistory returns the fuel_level series for one vehicle in [from, to)
// — separate from refuel transactions in fuel_records. Empty readings
// are skipped (NULL in fuel_level).
func (s *Store) FuelHistory(ctx context.Context, vehicleID string, from, to time.Time, limit int) ([]Ping, error) {
	if limit <= 0 || limit > 50000 {
		limit = 5000
	}
	rows, err := s.tel().Query(ctx, sqlFuelHistory, vehicleID, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ping
	for rows.Next() {
		var p Ping
		p.VehicleID = vehicleID
		if err := rows.Scan(&p.TS, &p.Lat, &p.Lng, &p.SpeedKmh, &p.FuelLevel, &p.Ignition, &p.Odo); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FuelEvents returns auto-detected events for one vehicle. kind is optional
// ("refuel" | "drop" | ""), confidence is optional ("high" | "medium" | "low" | "").
func (s *Store) FuelEvents(ctx context.Context, vehicleID string, from, to time.Time, kind, confidence string, limit int) ([]FuelEvent, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	const q = `
        SELECT id, vehicle_id, kind, ts, delta_pct, delta_litres,
               before_pct, after_pct, odo, speed_kmh, ignition,
               confidence, COALESCE(notes,''), COALESCE(fuel_record_id,'')
        FROM fuel_events
        WHERE vehicle_id = $1 AND ts BETWEEN $2 AND $3
          AND ($4 = '' OR kind = $4)
          AND ($5 = '' OR confidence = $5)
        ORDER BY ts DESC LIMIT $6`
	rows, err := s.tel().Query(ctx, q, vehicleID, from, to, kind, confidence, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FuelEvent
	for rows.Next() {
		var ev FuelEvent
		if err := rows.Scan(
			&ev.ID, &ev.VehicleID, &ev.Kind, &ev.TS, &ev.DeltaPct, &ev.DeltaLitres,
			&ev.BeforePct, &ev.AfterPct, &ev.Odo, &ev.SpeedKmh, &ev.Ignition,
			&ev.Confidence, &ev.Notes, &ev.FuelRecordID,
		); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// FleetFuelAnomalies returns recent drops + low-confidence refuels across
// the whole fleet, oldest excluded — sorted by ts desc. Used by the
// dashboard's "fuel anomaly" hot-list.
func (s *Store) FleetFuelAnomalies(ctx context.Context, from, to time.Time, limit int) ([]FuelEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	const q = `
        SELECT id, vehicle_id, kind, ts, delta_pct, delta_litres,
               before_pct, after_pct, odo, speed_kmh, ignition,
               confidence, COALESCE(notes,''), COALESCE(fuel_record_id,'')
        FROM fuel_events
        WHERE ts BETWEEN $1 AND $2
          AND (kind = 'drop' OR (kind = 'refuel' AND confidence = 'low'))
        ORDER BY ts DESC LIMIT $3`
	rows, err := s.tel().Query(ctx, q, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FuelEvent
	for rows.Next() {
		var ev FuelEvent
		if err := rows.Scan(
			&ev.ID, &ev.VehicleID, &ev.Kind, &ev.TS, &ev.DeltaPct, &ev.DeltaLitres,
			&ev.BeforePct, &ev.AfterPct, &ev.Odo, &ev.SpeedKmh, &ev.Ignition,
			&ev.Confidence, &ev.Notes, &ev.FuelRecordID,
		); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// FuelSummary aggregates daily rows for one vehicle in [from, to]. Used
// by the per-vehicle fuel-summary endpoint to give distance, fuel used,
// efficiency in km/L, and event counts at a glance.
type FuelSummary struct {
	VehicleID      string    `json:"vehicleId"`
	From           time.Time `json:"from"`
	To             time.Time `json:"to"`
	DistanceKm     float64   `json:"distanceKm"`
	FuelUsedLitres *float64  `json:"fuelUsedLitres,omitempty"`
	KmPerLitre     *float64  `json:"kmPerLitre,omitempty"`
	RefuelCount    int       `json:"refuelCount"`
	DropCount      int       `json:"dropCount"`
	RefuelLitres   *float64  `json:"refuelLitres,omitempty"`
	DropLitres     *float64  `json:"dropLitres,omitempty"`
}

func (s *Store) FuelSummary(ctx context.Context, vehicleID string, from, to time.Time) (*FuelSummary, error) {
	out := &FuelSummary{VehicleID: vehicleID, From: from, To: to}

	// Daily rollup totals
	const q1 = `
        SELECT COALESCE(SUM(distance_km), 0),
               SUM(fuel_used_litres)
        FROM telemetry_daily
        WHERE vehicle_id = $1 AND day >= $2::date AND day <= $3::date`
	var fuelUsed *float64
	if err := s.tel().QueryRow(ctx, q1, vehicleID, from, to).Scan(&out.DistanceKm, &fuelUsed); err != nil {
		return nil, err
	}
	out.FuelUsedLitres = fuelUsed
	if fuelUsed != nil && *fuelUsed > 0 && out.DistanceKm > 0 {
		eff := out.DistanceKm / *fuelUsed
		out.KmPerLitre = &eff
	}

	// Event counts and litre totals
	const q2 = `
        SELECT
            COALESCE(SUM(CASE WHEN kind='refuel' THEN 1 ELSE 0 END), 0),
            COALESCE(SUM(CASE WHEN kind='drop'   THEN 1 ELSE 0 END), 0),
            SUM(CASE WHEN kind='refuel' THEN delta_litres END),
            SUM(CASE WHEN kind='drop'   THEN delta_litres END)
        FROM fuel_events
        WHERE vehicle_id = $1 AND ts BETWEEN $2 AND $3`
	var refLitres, dropLitres *float64
	if err := s.tel().QueryRow(ctx, q2, vehicleID, from, to).Scan(
		&out.RefuelCount, &out.DropCount, &refLitres, &dropLitres,
	); err != nil {
		return nil, err
	}
	out.RefuelLitres = refLitres
	out.DropLitres = dropLitres
	return out, nil
}

// PurgeBefore drops pings older than the cutoff. Called by cmd/telemetry-purge.
//
// On a Timescale hypertable this uses drop_chunks, which unlinks whole chunks
// as a metadata operation. The DELETE it replaces walked and marked every
// individual row: on a table taking ~1.7M rows a day that is a long-running,
// WAL-heavy statement that leaves behind exactly as many dead tuples as it
// removed rows, for autovacuum to chase afterwards — all on the instance
// serving user traffic at the time.
//
// drop_chunks only removes chunks lying ENTIRELY before the cutoff, so the
// retention boundary is now chunk-granular rather than row-granular: some rows
// slightly older than the cutoff survive until their whole chunk ages out.
// That is the standard trade and the right one here — retention is a policy in
// days, not a promise to the second. The returned count is chunks dropped, not
// rows, which is why the caller logs it with its own wording.
//
// Without the extension (local dev on plain Postgres) it falls back to the
// bounded DELETE.
func (s *Store) PurgeBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var isHypertable bool
	err := s.tel().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM timescaledb_information.hypertables
			 WHERE hypertable_name = $1
		)`, PingsTable).Scan(&isHypertable)
	if err != nil {
		// No timescaledb_information schema means no extension: fall through
		// to the DELETE rather than failing the purge entirely.
		isHypertable = false
	}

	if isHypertable {
		rows, derr := s.tel().Query(ctx,
			`SELECT drop_chunks($1, older_than => $2::timestamptz)`, PingsTable, cutoff)
		if derr != nil {
			return 0, fmt.Errorf("drop_chunks %s: %w", PingsTable, derr)
		}
		defer rows.Close()
		var dropped int64
		for rows.Next() {
			dropped++
		}
		return dropped, rows.Err()
	}

	tag, err := s.tel().Exec(ctx, sqlPurgeBefore, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ──────────────────────────────── helpers ────────────────────────────────

func hashAPIKey(plaintext string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(plaintext)))
	return hex.EncodeToString(sum[:])
}

type rowScanner interface {
	Scan(...any) error
}

func scanPing(row rowScanner) (*Ping, error) {
	var p Ping
	var raw []byte
	err := row.Scan(
		&p.VehicleID, &p.DeviceID, &p.TS, &p.Lat, &p.Lng,
		&p.Altitude, &p.Heading, &p.SpeedKmh, &p.Satellites,
		&p.Odo, &p.FuelLevel, &p.Ignition, &p.EventID, &raw,
	)
	if err != nil {
		return nil, err
	}
	p.Raw = json.RawMessage(raw)
	return &p, nil
}
