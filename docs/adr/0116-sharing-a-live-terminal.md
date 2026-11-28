# 0116. Sharing a live terminal

- Status: Accepted
- Date: 2026-11-28

## Context

[ADR 0037](0037-a-terminal-on-a-server.md) ties a host or container shell to the person and browser session that opened it. Issue #637 asks that a teammate can watch or help in that shell. A host terminal runs as root. A container shell can have the same reach.

## Decision

- The session that opened the terminal can invite an install admin or the install owner, following the same role and reach as opening a terminal on that server. All four sharing methods and the attachments require a human sign-in. Personal and scoped API tokens have no terminal sharing grant.
- The recipient sees an invitation with Open and Decline wherever they are in the panel. It expires after five minutes and can be accepted once, by the named member. Acceptance binds it to the accepting sign-in session. Replacing an invitation creates a new identity. The recipient sees the same live PTY and the newest 256 KiB the agent keeps.
- View access lets a member see that retained output and subsequent output. It takes no fresh passkey because the recipient has the same terminal role and gains only read access to a shell whose owner explicitly approved sharing it. Join access can let another sign-in type into an existing root shell. Inviting a joiner therefore always requires a fresh passkey. The proof is bound to the terminal and the recipient and can be spent once. Accepting a join invitation also requires the recipient's fresh passkey. Its one-use proof names the terminal and the specific invitation. View invitations can be accepted in the recipient's signed-in session. Reconnecting to the accepted grant in that session needs no new proof.
- The owner starts with control. A joiner requests control and the owner explicitly hands it off or takes it back. The agent checks each write and resize against the connection's participant and the current writer generation. Each tenure has its own input offset. Already accepted input can finish draining, and unaccepted input from a previous tenure is discarded. A missing handoff acknowledgement leaves writes fenced until the owner re-establishes control.
- Each participant has an independent attachment and scrollback cursor. All render the writer's PTY grid and can scroll within the terminal when that grid is larger than their screen. An attachment from a different window of the same sign-in replaces only that participant's attachment. The writer's stream can backpressure the shell. A slower reader catches up from the retained output. An accepted participant can reconnect within ten minutes. The owner's connection can be absent for ten minutes while the others stay attached. A reconnect or another owner window preserves an explicit handoff. The owner takes control back through the terminal's controls.
- A participant can leave the shared session. Normal shutdown sends the shell's final output and exit reason to every attached participant. Revocation cuts off all of a participant's attachments, and removing a member, losing the terminal role, or ending the accepting sign-in ends the grant. The existing owner sign-in and shell lifetime rules still apply. An agent or control-plane restart ends the session. Offers, attachments and grants live in memory.
- Activity and the audit log show who invited, accepted, transferred control, revoked access or ended the terminal, and when. Audit records contain neither input nor output. The panel uses the existing terminal and phone keys for the current writer. Shared terminals are excluded from multi-tab input.

Persistent session recordings and links for people outside the install are deferred.
