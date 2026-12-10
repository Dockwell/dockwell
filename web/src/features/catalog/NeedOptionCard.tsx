// SPDX-License-Identifier: AGPL-3.0-only

import { cx } from "@dockwell/ui";
import { type ReactNode, useId } from "react";

/** A way to meet a need, with any action outside its radio label. */
export function NeedOptionCard({
  group,
  choice,
  selected,
  off,
  name,
  mark,
  detail,
  state,
  stateHasLink,
  onPick,
  children,
}: {
  group: string;
  choice: string;
  selected: boolean;
  off: boolean;
  name: ReactNode;
  mark?: ReactNode;
  detail?: ReactNode;
  state: ReactNode;
  stateHasLink?: boolean;
  onPick: (choice: string) => void;
  children?: ReactNode;
}) {
  const id = useId();
  const State = stateHasLink ? "p" : "span";
  const description = (
    <State id={`${id}-state`} className="catalog-need-server-state">
      {state}
    </State>
  );
  return (
    <div className={cx("catalog-need-server", "catalog-need-card", selected && "is-picked", off && "is-off")}>
      <label className="catalog-need-card-choice">
        <input
          type="radio"
          name={group}
          value={choice}
          checked={selected}
          disabled={off}
          aria-labelledby={id}
          aria-describedby={`${id}-state`}
          onChange={() => onPick(choice)}
        />
        <span id={id} className="catalog-need-server-name">
          {mark}
          {name}
        </span>
        {detail ? <code className="catalog-engine-version">{detail}</code> : null}
        {!off && !stateHasLink && description}
      </label>
      {(off || stateHasLink) && description}
      {children}
    </div>
  );
}
