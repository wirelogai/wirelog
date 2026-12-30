package db

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	// Keep few idle connections: each holds a 128 KiB protocol reader buffer.
	// FlushBuffer serializes inserts and QueryHandler caps concurrent queries at 4,
	// so 2 idle / 8 open per pool covers bursts without holding unused buffers.
	clickHouseMaxIdleConns    = 2
	clickHouseMaxOpenConns    = 8
	clickHouseConnMaxLifetime = 5 * time.Minute
)

func clickHouseOptions(dsn string) (*clickhouse.Options, error) {
	opts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse clickhouse dsn: %w", err)
	}
	if opts.MaxIdleConns == 0 {
		opts.MaxIdleConns = clickHouseMaxIdleConns
	}
	if opts.MaxOpenConns == 0 {
		opts.MaxOpenConns = max(opts.MaxIdleConns+2, clickHouseMaxOpenConns)
	}
	if opts.ConnMaxLifetime == 0 {
		opts.ConnMaxLifetime = clickHouseConnMaxLifetime
	}
	// Release per-connection write and compression buffers when a connection
	// returns to the idle pool so a large batch or query does not stay pinned.
	opts.FreeBufOnConnRelease = true
	return opts, nil
}

// ConnectClickHouse opens and pings a ClickHouse connection.
func ConnectClickHouse(ctx context.Context, dsn string) (driver.Conn, error) {
	opts, err := clickHouseOptions(dsn)
	if err != nil {
		return nil, err
	}
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("open clickhouse: %w", err)
	}
	pingErr := conn.Ping(ctx)
	if pingErr != nil {
		closeErr := conn.Close()
		if closeErr != nil {
			log.Printf("failed to close clickhouse connection after ping failure: %v", closeErr)
		}
		return nil, fmt.Errorf("ping clickhouse: %w", pingErr)
	}
	return conn, nil
}
