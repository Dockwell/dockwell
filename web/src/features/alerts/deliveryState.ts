// SPDX-License-Identifier: AGPL-3.0-only

import {
  type AlertDelivery,
  AlertDeliveryOutcome_Code as Code,
  AlertDeliveryOutcome_Reason as Reason,
} from "@dockwell/api";
import { STATUS, type Status, type Tone } from "@dockwell/ui";
import type { MessageDescriptor } from "@lingui/core";
import { msg } from "@lingui/core/macro";

import { deliveryOutcome } from "./deliveryOutcome";

export type DeliveryState = "delivered" | "partial" | "pending" | "retrying" | "rate_limited" | "skipped" | "failed";

export function deliveryState(delivery: AlertDelivery): DeliveryState {
  const { code, lastAttempt, reason } = deliveryOutcome(delivery);
  switch (code) {
    case Code.SENT:
      return "delivered";
    case Code.SOME_RECIPIENTS_REFUSED:
      return "partial";
    case Code.RESOLVED_BEFORE_SEND:
    case Code.CHANNEL_REMOVED:
      return "skipped";
    case Code.RATE_LIMITED:
      return "rate_limited";
    case Code.PENDING:
      if (reason === Reason.WAIT_RATE_LIMIT || lastAttempt?.code === Code.RATE_LIMITED) return "rate_limited";
      return lastAttempt ? "retrying" : "pending";
    default:
      return delivery.ok ? "delivered" : "failed";
  }
}

export const deliveryStatus: Record<DeliveryState, { status: Status; word: MessageDescriptor }> = {
  delivered: { status: "healthy", word: msg`Delivered` },
  partial: { status: "degraded", word: msg`Partially delivered` },
  pending: { status: "deploying", word: msg`Pending` },
  retrying: { status: "deploying", word: msg`Retrying` },
  rate_limited: { status: "degraded", word: msg`Rate limited` },
  skipped: { status: "stopped", word: msg`Skipped` },
  failed: { status: "down", word: msg`Failed` },
};

export function deliveryCallout(state: DeliveryState) {
  const { status } = deliveryStatus[state];
  const tone: Tone =
    status === "healthy" ? "healthy" : status === "down" ? "critical" : status === "degraded" ? "warning" : "info";
  return { tone, shape: STATUS[status].shape };
}
