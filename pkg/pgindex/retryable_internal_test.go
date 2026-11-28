// Copyright 2023-2026 Ant Investor Ltd
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pgindex

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestRetryable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code string
		want bool
	}{
		{"40P01", true}, // deadlock
		{"55P03", true}, // lock_not_available
		{"40001", true}, // serialization_failure
		{"57014", true}, // query_canceled
		{"42P07", true}, // duplicate_table: racing CREATE ... IF NOT EXISTS
		{"42710", true}, // duplicate_object: racing CREATE TABLE IF NOT EXISTS on its row type
		{"23505", true}, // unique_violation on pg_type/pg_class during that race
		{"42704", true}, // undefined_object
		{"42601", false},
		{"23502", false},
	}
	for _, tc := range tests {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			err := fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: tc.code})
			if got := retryable(err); got != tc.want {
				t.Fatalf("retryable(%s) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
	if retryable(errors.New("plain")) {
		t.Fatal("a non-Postgres error is not retryable")
	}
}

func TestTimeoutFromEnv(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":     DefaultTimeout,
		"45m":  45 * time.Minute,
		"0":    DefaultTimeout,
		"-5m":  DefaultTimeout,
		"soon": DefaultTimeout,
	} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(TimeoutEnv, raw)
			if got := TimeoutFromEnv(context.Background()); got != want {
				t.Fatalf("TimeoutFromEnv(%q) = %v, want %v", raw, got, want)
			}
		})
	}
	if got := TimeoutFromEnv(nil); got <= 0 { //nolint:staticcheck // a nil context must not panic
		t.Fatal("nil context")
	}
}
