-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TABLE fleet_addresses (
    environment TEXT NOT NULL,
    service TEXT NOT NULL,
    slot INTEGER NOT NULL UNIQUE CHECK (slot >= 1 AND slot <= 62),
    protected INTEGER NOT NULL DEFAULT 0 CHECK (protected IN (0, 1)),
    PRIMARY KEY (environment, service)
);
