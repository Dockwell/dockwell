// SPDX-License-Identifier: AGPL-3.0-only

import { Code, ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { TerminalService, type WatchTerminalSharingResponse } from "@dockwell/api";
import { createContext, type ReactNode, useContext, useEffect, useState, useSyncExternalStore } from "react";

import { isSessionEnded } from "../../lib/errors";
import { delay, keepTrying } from "../../lib/retry";
import { useMay } from "../auth/may";
import { TerminalInvitations } from "./TerminalSharing";

interface SharingState {
  snapshot?: WatchTerminalSharingResponse;
  opened?: { terminalId: string; invitationId: string };
}

const Sharing = createContext<SharingState>({});

const visible = () => document.visibilityState !== "hidden";
function watchVisibility(change: () => void): () => void {
  document.addEventListener("visibilitychange", change);
  return () => document.removeEventListener("visibilitychange", change);
}

export function TerminalSharingProvider({ children }: { children: ReactNode }) {
  const transport = useTransport();
  const may = useMay();
  const allowed = may(TerminalService.method.watchTerminalSharing).allowed;
  const shown = useSyncExternalStore(watchVisibility, visible, () => false);
  const [state, setState] = useState<SharingState>({});
  useEffect(() => {
    if (!allowed || !shown) return;
    const controller = new AbortController();
    const client = createClient(TerminalService, transport);
    // HTTP/1.1 tunnels share a small pool across tabs. A spare long-running
    // stream could occupy the connection needed to attach or type.
    const navigation = performance.getEntriesByType?.("navigation")[0] as PerformanceNavigationTiming | undefined;
    const snapshotOnly = window.location.protocol === "http:" || navigation?.nextHopProtocol === "http/1.1";
    void keepTrying(
      controller.signal,
      { minMs: 1_000, maxMs: 15_000 },
      async (connected, signal) => {
        let wait = 1_000;
        do {
          for await (const snapshot of client.watchTerminalSharing({ snapshotOnly }, { signal })) {
            if (signal.aborted) return "done";
            connected();
            setState((old) => ({ ...old, snapshot }));
            wait = snapshot.invitations.length || snapshot.terminals.length ? 1_000 : Math.min(wait * 2, 8_000);
          }
          if (snapshotOnly) await delay(wait, signal);
        } while (snapshotOnly && !signal.aborted);
        return undefined;
      },
      (err) =>
        isSessionEnded(err) || [Code.Unimplemented, Code.PermissionDenied].includes(ConnectError.from(err).code)
          ? "done"
          : undefined,
    );
    return () => controller.abort();
  }, [allowed, shown, transport]);

  const opened = (terminalId: string, invitationId: string) =>
    setState((old) => ({ ...old, opened: { terminalId, invitationId } }));

  return (
    <Sharing.Provider value={allowed ? state : {}}>
      {allowed && state.snapshot?.invitations.length ? (
        <TerminalInvitations invitations={state.snapshot.invitations} onOpen={opened} />
      ) : null}
      {children}
    </Sharing.Provider>
  );
}

export function useTerminalSharing(): SharingState {
  return useContext(Sharing);
}
