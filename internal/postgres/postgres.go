// Package postgres opens a certificate-verified PostgreSQL connection for
// the hosted console. It reads connection credentials from a mounted file.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Open refuses connection strings that could use a plaintext connection,
// skip hostname verification, or switch to another host on failure.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	dsn, err := readConnectionFile(path)
	if err != nil {
		return nil, err
	}
	config, err := verifiedConfig(dsn)
	if err != nil {
		return nil, err
	}
	config.ConnectTimeout = 5 * time.Second
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(4)
	db.SetConnMaxIdleTime(time.Minute)
	connect, cancel := context.WithTimeout(ctx, config.ConnectTimeout)
	defer cancel()
	if err := db.PingContext(connect); err != nil {
		_ = db.Close()
		return nil, errors.New("postgres: could not connect and verify the configured PostgreSQL server")
	}
	return db, nil
}

func readConnectionFile(path string) (string, error) {
	file, err := os.Open(path) // #nosec G304 -- the installer chooses the PostgreSQL credential file.
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 8193))
	if err != nil || len(data) > 8192 {
		return "", errors.New("postgres: could not read the connection file")
	}
	defer clear(data)
	return strings.TrimSpace(string(data)), nil
}

func verifiedConfig(dsn string) (*pgx.ConnConfig, error) {
	endpoint, err := url.Parse(dsn)
	if err != nil || (endpoint.Scheme != "postgres" && endpoint.Scheme != "postgresql") ||
		endpoint.Hostname() == "" || strings.Contains(endpoint.Host, ",") || endpoint.Fragment != "" {
		return nil, errors.New("postgres: connection file must contain one PostgreSQL URL")
	}
	query, err := url.ParseQuery(endpoint.RawQuery)
	if err != nil || len(query["sslmode"]) != 1 || query.Get("sslmode") != "verify-full" {
		return nil, errors.New("postgres: the connection must use sslmode=verify-full")
	}
	for name := range query {
		if name != "sslmode" && name != "sslrootcert" {
			return nil, errors.New("postgres: connection options must be sslmode or sslrootcert")
		}
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil || config.TLSConfig == nil || config.TLSConfig.InsecureSkipVerify ||
		config.TLSConfig.ServerName != endpoint.Hostname() || len(config.Fallbacks) != 0 {
		return nil, errors.New("postgres: could not configure a verified PostgreSQL connection")
	}
	return config, nil
}
