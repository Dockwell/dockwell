// SPDX-License-Identifier: AGPL-3.0-only

import { type AutomaticUpdates, ChangeService, type Server } from "@dockwell/api";
import { Button, Sheet, Switch, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type FormEvent, useId, useState } from "react";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useReadAgainOnceOver } from "../changes/follow";
import { useScheduleWords } from "./scheduleWords";

export function UpdateScheduleButton({
  server,
  automatic,
  onChanged,
}: {
  server: Server;
  automatic: AutomaticUpdates;
  onChanged: () => void;
}) {
  const { t } = useLingui();
  const [open, setOpen] = useState(false);
  const may = useMay()(ChangeService.method.proposeChange);
  const changes = useChangeSheet();
  const readAgain = useReadAgainOnceOver(onChanged);
  const name = server.name;
  const resource = { kind: "updates.schedule", scope: server.id, name: "default" };
  const plan = (value: { updateTime: string; rebootTime: string; keepNativeReboot: boolean } | undefined) => {
    setOpen(false);
    changes.open({
      kind: "propose",
      summary: value
        ? automatic.scheduleDrifted
          ? t`Put back the update time on ${name}`
          : t`Change automatic updates on ${name}`
        : t`Stop managing update times on ${name}`,
      edits: [
        value ? { resource, spec: { kind: { case: "automaticUpdateSchedule", value } } } : { resource, delete: true },
      ],
      onClose: readAgain,
    });
  };

  if (automatic.scheduleDrifted) {
    return (
      <div className="updates-schedule-actions">
        <Button
          size="sm"
          variant="secondary"
          disabled={!automatic.scheduleRepairable}
          onClick={() =>
            plan({
              updateTime: automatic.savedUpdateTime,
              rebootTime: automatic.savedRebootTime,
              keepNativeReboot: automatic.savedNativeReboot,
            })
          }
          {...may.off}
        >
          <Trans>Put back Dockwell’s time</Trans>
        </Button>
        <Button size="sm" variant="ghost" onClick={() => plan(undefined)} {...may.off}>
          <Trans>Stop managing</Trans>
        </Button>
      </div>
    );
  }

  return (
    <>
      <Button
        size="sm"
        variant="secondary"
        disabled={!automatic.scheduleEditable}
        onClick={() => setOpen(true)}
        {...may.off}
      >
        {t({ message: "Edit schedule", context: "automatic package updates" })}
      </Button>
      {open ? <UpdateScheduleForm automatic={automatic} review={plan} close={() => setOpen(false)} /> : null}
    </>
  );
}

function UpdateScheduleForm({
  automatic,
  close,
  review,
}: {
  automatic: AutomaticUpdates;
  close: () => void;
  review: (value: { updateTime: string; rebootTime: string; keepNativeReboot: boolean }) => void;
}) {
  const { t } = useLingui();
  const time = useScheduleWords();
  const form = useId();
  const [updateTime, setUpdateTime] = useState(automatic.updateTime);
  const [reboot, setReboot] = useState(automatic.rebootEnabled || Boolean(automatic.rebootTime));
  const [rebootAt, setRebootAt] = useState(automatic.rebootTime);
  const wasOn = automatic.rebootEnabled || Boolean(automatic.rebootTime);
  const rebootTime = reboot ? rebootAt : "";
  const rebootChanged = reboot !== wasOn || (reboot && rebootTime !== automatic.rebootTime);
  const keepNativeReboot = !rebootChanged && (!automatic.scheduleManaged || automatic.savedNativeReboot);
  const changed = updateTime !== automatic.updateTime || rebootChanged;
  const canReview = changed && updateTime !== "" && (!reboot || rebootTime !== "" || keepNativeReboot);

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (canReview) review({ updateTime, rebootTime: keepNativeReboot ? "" : rebootTime, keepNativeReboot });
  };

  return (
    <Sheet
      open
      title={t`Automatic update schedule`}
      onClose={close}
      footer={
        <>
          <Button variant="ghost" onClick={close}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" icon="commit" type="submit" form={form} disabled={!canReview}>
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <form id={form} className="updates-schedule-form" onSubmit={submit}>
        <TextField
          type="time"
          label={t`Update time`}
          hint={time(updateTime, automatic.serverTimeZone)}
          value={updateTime}
          onChange={(event) => setUpdateTime(event.target.value)}
          required
        />
        <Switch
          label={t`Automatic reboot`}
          description={t`Reboots at the chosen time if updates require it.`}
          checked={reboot}
          onChange={setReboot}
        />
        {reboot ? (
          <TextField
            type="time"
            label={t`Reboot time`}
            hint={
              rebootAt ? (
                <>
                  {time(rebootAt, automatic.serverTimeZone)}
                  {rebootAt < updateTime ? (
                    <>
                      <br />
                      {t`Reboot may wait until the next day.`}
                    </>
                  ) : null}
                </>
              ) : wasOn && !automatic.rebootTime ? (
                t`Uses the package updater’s reboot settings`
              ) : undefined
            }
            value={rebootAt}
            onChange={(event) => setRebootAt(event.target.value)}
            required={!keepNativeReboot}
          />
        ) : null}
      </form>
    </Sheet>
  );
}
