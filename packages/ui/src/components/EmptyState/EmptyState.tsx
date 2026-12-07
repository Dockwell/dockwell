// SPDX-License-Identifier: AGPL-3.0-only

import type { ReactNode } from "react";

import { cx } from "../../lib/cx";
import { Icon } from "../Icon/Icon";
import type { IconName } from "../Icon/icons";
import "./EmptyState.css";

export interface EmptyStateProps {
  icon: IconName;
  /** The fact, short. */
  title: ReactNode;
  /** What it means, when the title and the action don't say it. One line. */
  children?: ReactNode;
  /** One large button or link, when there is a next step. */
  action?: ReactNode;
  /**
   * Tiles or cards to choose the next step from, such as the ways a first app comes in.
   * Shown inside the same resting panel as every other empty state so every list holds
   * the page's edges consistently (#1073, G5).
   */
  choices?: ReactNode;
  className?: string;
}

/**
 * Nothing here yet: why, and the next step. The one way every screen says so: an icon,
 * the fact, a line at most and the action or choices, on a resting panel. Standing in a
 * page, it is the panel; inside a panel, a table or a sheet, it is that container's body
 * and draws no box of its own.
 */
export function EmptyState({ icon, title, children, action, choices, className }: EmptyStateProps) {
  return (
    <div className={cx("dw-empty-state", "empty-state", choices ? "has-choices" : null, className)}>
      <span className="dw-empty-state-icon">
        <Icon name={icon} size={20} />
      </span>
      <h2 className="dw-text-heading dw-empty-state-title">{title}</h2>
      {children ? <div className="dw-empty-state-text">{children}</div> : null}
      {action ? <div className="dw-empty-state-action">{action}</div> : null}
      {choices ? <div className="dw-empty-state-choices">{choices}</div> : null}
    </div>
  );
}
