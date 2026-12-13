-- SPDX-License-Identifier: AGPL-3.0-only
-- What an active DNS provider move waits on, a person or a failure, and since
-- when, and the providers that didn't answer for a serving server at the last
-- check, for its built-in alerts. See docs/adr/0138-moving-a-live-fleet-domain-between-dns-providers.md, section 8.
ALTER TABLE dns_provider_moves ADD COLUMN waiting_on TEXT NOT NULL DEFAULT '';
ALTER TABLE dns_provider_moves ADD COLUMN waiting_since INTEGER;
ALTER TABLE dns_provider_moves ADD COLUMN gaps TEXT NOT NULL DEFAULT '';
-- Whether public DNS ever named a destination nameserver, as a blind stretch
-- doesn't: only then may visitors ask the destination.
ALTER TABLE dns_provider_moves ADD COLUMN destination_seen INTEGER NOT NULL DEFAULT 0;
-- When the current stretch of unreadable checks began, so a sustained outage
-- takes over the wait after ten minutes without backdating across a stop.
ALTER TABLE dns_provider_moves ADD COLUMN cant_tell_since INTEGER;
