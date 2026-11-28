-- SPDX-License-Identifier: AGPL-3.0-only

CREATE TABLE mesh_networks (
    server_id TEXT PRIMARY KEY REFERENCES servers(id) ON DELETE CASCADE,
    report TEXT NOT NULL
);
