// SPDX-License-Identifier: AGPL-3.0-only

import type { ReactNode } from "react";

import { MiddleName } from "../changes/MiddleName";

import "./ServerSheetName.css";

/**
 * The server a sheet acts on, under its title: in mono, as a machine's value, on one
 * line, shortened in the middle, whole on hover and to a screen reader. The title says
 * what the sheet does, so a long name never breaks inside it. What the subtitle said
 * besides, such as how many apps run there, follows on a line of its own.
 */
export function ServerSheetName({ name, also }: { name: string; also?: ReactNode }) {
  return (
    <>
      <MiddleName name={name} fit tail={12} className="server-sheet-name" />
      {also ? <span className="server-sheet-also">{also}</span> : null}
    </>
  );
}
