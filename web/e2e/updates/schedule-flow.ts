// SPDX-License-Identifier: AGPL-3.0-only

import type { Page } from "playwright-core";
import { onTop } from "../sheets.ts";

export const flow = {
  async run(page: Page, shoot: (page: Page, name: string) => Promise<void>) {
    const card = page.getByRole("region", { name: "Automatic updates" });
    await card.getByRole("button", { name: "Edit schedule" }).click();
    const edit = onTop(page.getByRole("dialog", { name: "Automatic update schedule" }));
    if (
      (await edit.getByLabel("Update time").inputValue()) !== "06:00" ||
      !(await edit.getByRole("button", { name: "Review plan" }).isDisabled())
    ) {
      throw new Error("The schedule editor did not start at the native time with Review plan disabled");
    }
    await edit.getByLabel("Update time").fill("03:45");
    await edit.getByRole("switch", { name: "Automatic reboot" }).click();
    await edit.getByLabel("Reboot time").fill("05:30");
    await shoot(page, "update-schedule");
    await edit.getByRole("button", { name: "Review plan" }).click();
    const review = onTop(page.getByRole("dialog", { name: "Review plan" }));
    await review.getByText(/03:45 on the server \(UTC\).*for you/).waitFor();
    await review
      .getByText(/05:30 on the server \(UTC\).*for you/)
      .first()
      .waitFor();
    await review.getByText("Applying this asks for your passkey").waitFor();
    await shoot(page, "update-schedule-review");
    const code = await review.locator("#plan-confirm-why code").innerText();
    await review.getByLabel(/^Type .* to apply it$/).fill(code);
    await review.getByRole("button", { name: /^Apply plan/ }).click();
    await onTop(page.getByRole("dialog")).getByRole("button", { name: "Done", exact: true }).click({ timeout: 30_000 });
    await card.getByText(/03:45 on the server \(UTC\).*for you/).waitFor();
    await card.getByText(/05:30 on the server \(UTC\).*for you/).waitFor();
  },
};
