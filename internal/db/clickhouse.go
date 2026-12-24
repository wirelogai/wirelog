package db

import (
	"context"
	"fmt"
	"log"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// ConnectClickHouse opens and pings a ClickHouse connection.
func ConnectClickHouse(ctx context.Context, dsn string) (driver.Conn, error) {
	opts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse clickhouse dsn: %w", err)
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
