package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"wirelog/internal/db"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
)

// errRefused marks an event that cannot be sent to ClickHouse at all.
var errRefused = errors.New("refused")

// ClickHouse answers with one of these when the batch is not to blame, but the
// disk, its memory, the network, its settings or how much it has to do. A code that
// is missing here costs events, and one too many can stop intake: the batch is then
// tried for ever. Checked against the codes of 26.8, for a local server and plain
// MergeTree tables.
//
//nolint:gochecknoglobals // a constant list
var notTheBatch = []int32{
	// Files and the disk: reading, writing, opening, closing, seeking, creating, syncing, space.
	23, 24, 74, 75, 76, 77, 83, 84, 87, 88, 107, 172, 204, 214, 243, 272, 273, 274, 275, 294, 400, 458, 481, 504, 521, 531, 566, 586, 641, 678, 679, 740,
	173, 241, 776, 777, 778, // memory
	32, 33, 95, 96, 99, 100, 101, 102, 203, 209, 210, 279, 734, 749, 762, // the connection
	// Too slow, too many queries or parts, stopped, cancelled, no threads, overloaded.
	159, 160, 201, 202, 216, 236, 252, 364, 373, 394, 411, 439, 473, 677, 692, 700, 735, 745,
	// Tables or parts that are missing, replaced, locked or read-only, and access.
	60, 81, 164, 192, 193, 218, 232, 235, 242, 384, 497, 516, 667, 668, 733, 738, 774,
	425, 999, 1000, 1001, 1002, // errors of the system or a library, without a code of their own
}

func batchRefused(err error) bool {
	if exception, ok := errors.AsType[*clickhouse.Exception](err); ok {
		return !slices.Contains(notTheBatch, exception.Code)
	}
	return errors.Is(err, errRefused)
}

// InsertEvents writes events to ClickHouse and returns those it stored. A batch
// holds events of every project, so one that ClickHouse refuses must not hold back
// the others, backups, or erasures: it is dropped, but only if ClickHouse stores
// another one. With an error it also returns those to try again: all that are not
// stored, because then nothing is dropped.
func InsertEvents(ctx context.Context, ch driver.Conn, events []EnrichedEvent) (stored, left []EnrichedEvent, err error) {
	if len(events) == 0 {
		return nil, nil, nil
	}
	refusal := insertBatch(ctx, ch, events)
	if refusal == nil {
		return events, nil, nil
	}
	if !batchRefused(refusal) {
		return nil, events, refusal
	}
	stored, left, err = insertParts(ctx, ch, events)
	if err != nil {
		return stored, left, err
	}
	if len(stored) == 0 && insertBatch(ctx, ch, []EnrichedEvent{probeEvent()}) != nil {
		return nil, events, refusal // the events may be fine
	}
	log.Printf("dropped %d events that ClickHouse refuses: %v", len(events)-len(stored), db.LogText(refusal))
	return stored, nil, nil
}

// probeEvent shows whether ClickHouse stores events at all. It belongs to no
// project, so nobody sees it, and it is always the same one, so there is one row.
func probeEvent() EnrichedEvent {
	at := time.Unix(1_700_000_000, 0).UTC()
	return EnrichedEvent{ProjectID: uuid.Nil.String(), InsertID: "probe", EventType: "probe", Time: at, ReceivedAt: at}
}

// insertParts splits a refused batch until only events that are refused on their own
// are missing from stored. When it cannot go on, it also returns what is not stored.
func insertParts(ctx context.Context, ch driver.Conn, batch []EnrichedEvent) (stored, left []EnrichedEvent, err error) {
	var refused []EnrichedEvent
	parts := [][]EnrichedEvent{batch} // each was refused, or is half of one that was
	for first := true; len(parts) > 0; first = false {
		part := parts[0]
		parts = parts[1:]
		if !first {
			err = insertBatch(ctx, ch, part)
			if err == nil {
				stored = append(stored, part...)
				continue
			}
			if !batchRefused(err) {
				return stored, slices.Concat(refused, part, slices.Concat(parts...)), err
			}
		}
		if len(part) == 1 {
			refused = append(refused, part[0])
			continue
		}
		middle := len(part) / 2
		parts = append([][]EnrichedEvent{part[:middle], part[middle:]}, parts...)
	}
	return stored, nil, nil
}

func insertBatch(ctx context.Context, ch driver.Conn, events []EnrichedEvent) error {
	// Clients choose event times, and tables are split by month. By default
	// ClickHouse refuses a batch that touches more than 100 months.
	insertCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"max_partitions_per_insert_block": 0}))
	batch, err := ch.PrepareBatch(insertCtx, `INSERT INTO events (
		project_id, insert_id, event_type,
		event_properties, event_properties_num, event_properties_bool, event_properties_null,
		user_id, device_id, session_id,
		user_properties, user_properties_num, user_properties_bool, user_properties_null,
		_ip, _ua, _browser, _browser_version, _os, _os_version,
		_device_type, _platform, _library,
		_ingest_origin,
		_url, _path, _path_clean, _hostname, _title, _referrer, _referrer_domain,
		_geo_source, _geo_country, _geo_region, _geo_region_code,
		_geo_city, _geo_continent, _geo_timezone, _geo_metro_code, _geo_postal_code,
		_geo_latitude, _geo_longitude, time, _server_time
	)`)
	if err != nil {
		return fmt.Errorf("prepare batch: %w", err)
	}
	defer batch.Close()

	for i := range events {
		e := &events[i]
		appendErr := batch.Append(
			e.ProjectID,
			e.InsertID,
			e.EventType,
			e.EventProperties,
			e.EventPropertiesNum,
			e.EventPropertiesBool,
			e.EventPropertiesNull,
			e.UserID,
			e.DeviceID,
			e.SessionID,
			e.UserProperties,
			e.UserPropertiesNum,
			e.UserPropertiesBool,
			e.UserPropertiesNull,
			e.IP,
			e.UA,
			e.Browser,
			e.BrowserVersion,
			e.OS,
			e.OSVersion,
			e.DeviceType,
			e.Platform,
			e.Library,
			e.Origin,
			e.PageURL,
			e.PagePath,
			e.PagePathClean,
			e.PageHostname,
			e.PageTitle,
			e.PageReferrer,
			e.PageReferrerDomain,
			e.GeoSource,
			e.Country,
			e.Region,
			e.RegionCode,
			e.City,
			e.Continent,
			e.Timezone,
			e.MetroCode,
			e.PostalCode,
			e.Latitude,
			e.Longitude,
			e.Time,
			e.ReceivedAt,
		)
		if appendErr != nil {
			return fmt.Errorf("%w: append event: %w", errRefused, appendErr)
		}
	}

	sendErr := batch.Send()
	if sendErr != nil {
		return fmt.Errorf("send batch: %w", sendErr)
	}
	return nil
}
