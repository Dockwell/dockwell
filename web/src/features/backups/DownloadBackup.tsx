// SPDX-License-Identifier: AGPL-3.0-only

import { useTransport } from "@connectrpc/connect-query";
import { type Backup, BackupService, BackupState, downloadBackupURL, StepUpAction } from "@dockwell/api";
import { Button, Callout, CopyButton, Sheet } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useId, useRef, useState } from "react";

import { useMay } from "../auth/may";
import { stepUp } from "../auth/stepUp";

/** The recorded source, which can change if a copy disappears before it opens. */
export function backupDownloadCopy(backup: Backup): "open" | "sealed" | undefined {
  if (backup.state !== BackupState.DONE) return undefined;
  if (backup.downloadableOnServer) return "open";
  if (backup.downloadableOffSite) return "sealed";
  return undefined;
}

export function useBackupDownload() {
  const { t } = useLingui();
  const transport = useTransport();
  const may = useMay()(BackupService.method.downloadBackup);
  const [backup, setBackup] = useState<Backup>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const frame = useRef<HTMLIFrameElement>(null);
  const target = useId();
  const label = (b: Backup) => (backupDownloadCopy(b) === "sealed" ? t`Download (sealed)` : t`Download (open)`);
  const choose = (b: Backup) => {
    setError("");
    setBackup(b);
  };
  const download = async () => {
    if (!backup || busy || !may.allowed) return;
    setBusy(true);
    setError("");
    let form: HTMLFormElement | undefined;
    try {
      const proof = await stepUp(transport, StepUpAction.DOWNLOAD_BACKUP, backup.id);
      // A form hands the streamed response to the browser's download manager.
      // The passkey proof goes in the body and never becomes part of a URL.
      form = document.createElement("form");
      form.hidden = true;
      form.method = "POST";
      form.action = downloadBackupURL({ id: backup.id });
      form.target = target;
      const input = document.createElement("input");
      input.type = "hidden";
      input.name = "proof";
      input.value = proof;
      form.append(input);
      document.body.append(form);
      form.submit();
      setBackup(undefined);
    } catch {
      setError(t`Passkey confirmation didn't finish. Try downloading the backup again.`);
    } finally {
      form?.remove();
      setBusy(false);
    }
  };
  const reportRefusal = () => {
    const response = frame.current?.contentDocument?.body?.textContent;
    if (!response) return;
    try {
      const result: { message?: string } = JSON.parse(response);
      setError(
        /^(no copy is available|the destination no longer holds)/i.test(result.message ?? "")
          ? t`This backup has no copy available. Reconnect its server or choose another backup.`
          : t`The download couldn't start. Check the server or backup destination, then try again.`,
      );
    } catch {
      setError(t`The download couldn't start. Try again.`);
    }
  };
  const openCommand = "dockwell open-backup <file>";
  const dialog = (
    <>
      <iframe title={t`Backup download`} name={target} ref={frame} onLoad={reportRefusal} hidden />
      {error && !backup ? <Callout tone="critical">{error}</Callout> : null}
      {backup ? (
        <Sheet
          open
          compact
          title={label(backup)}
          onClose={() => setBackup(undefined)}
          footer={
            <>
              <Button variant="ghost" disabled={busy} onClick={() => setBackup(undefined)}>
                <Trans>Cancel</Trans>
              </Button>
              <Button icon="download" variant="primary" loading={busy} onClick={() => void download()}>
                <Trans>Confirm with passkey</Trans>
              </Button>
            </>
          }
        >
          {error ? <Callout tone="critical">{error}</Callout> : null}
          {backup.downloadableOffSite ? (
            <Callout
              title={t`Open a sealed copy`}
              actions={<CopyButton text={openCommand} label={t`Copy command`} copiedLabel={t`Command copied`} />}
            >
              <Trans>
                Use <code>{openCommand}</code> with the passphrase that sealed it.
              </Trans>
            </Callout>
          ) : (
            <Callout title={t`Download an unencrypted copy`}>
              <Trans>This file contains the app's data.</Trans>
            </Callout>
          )}
        </Sheet>
      ) : null}
    </>
  );
  return { choose, dialog, label, may };
}
