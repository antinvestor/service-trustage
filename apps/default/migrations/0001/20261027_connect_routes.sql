-- Copyright 2023-2026 Ant Investor Ltd
--
-- Licensed under the Apache License, Version 2.0 (the "License").

-- Self-registered connect.call routes.
--
-- GORM AutoMigrate in repository/migrate.go is the source of truth; this file
-- mirrors it and is idempotent so it is safe in either order.
--
-- connect_routes: proto package prefix -> base URL of the service serving it,
--   registered by that service's setup Job (RegisterConnectRoute). The first
--   registrant (owner = its service account subject) owns the prefix. The
--   table is platform-wide, so no RLS policy is installed on it.

CREATE TABLE IF NOT EXISTS connect_routes (
    id           VARCHAR(50) PRIMARY KEY,
    tenant_id    VARCHAR(50),
    partition_id VARCHAR(50),
    access_id    VARCHAR(50),
    created_by   VARCHAR(50),
    modified_by  VARCHAR(50),
    version      BIGINT DEFAULT 0,
    prefix       TEXT NOT NULL,
    base_url     TEXT NOT NULL,
    owner        TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    modified_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    deleted_at   TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_cr_prefix_unique
    ON connect_routes (prefix)
    WHERE deleted_at IS NULL;
