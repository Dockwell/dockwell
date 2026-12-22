// SPDX-License-Identifier: AGPL-3.0-only

import type { Flow } from "./flows.ts";
import { bytes, number } from "./wire.ts";

export const flow: Flow = {
  order: 82.5,
  shard: 1,
  async run(_, { context, origin, step }) {
    const phone = await context.newPage();
    try {
      await phone.setViewportSize({ width: 390, height: 844 });
      const price = Buffer.concat([bytes(1, "fsn1"), bytes(2, "4.60"), bytes(3, "0.011"), bytes(4, "EUR")]);
      const choice = (name: string, label: string, optional: Buffer[] = []) =>
        Buffer.concat([bytes(1, name), bytes(2, label), ...optional]);
      const catalog = Buffer.concat([
        number(1, 1),
        bytes(2, choice("fsn1", "Falkenstein")),
        bytes(3, choice("cx23", "2 vCPU, 4 GB", [bytes(3, "x86"), bytes(4, price), bytes(5, "fsn1")])),
        bytes(4, choice("ubuntu-24.04", "Ubuntu 24.04", [bytes(3, "x86")])),
        bytes(6, "edge"),
      ]);
      await phone.route(/\/ListHetznerOptions(?:\?|$)/, (route) =>
        route.fulfill({ contentType: "application/proto", body: catalog }),
      );
      await phone.goto(`${origin}/servers?closed=true`);
      await phone.getByRole("button", { name: "Add server", exact: true }).first().click();
      await phone.getByRole("button", { name: "Create on Hetzner", exact: true }).click();
      const sheet = phone.getByRole("dialog", { name: "Create on Hetzner" });
      await sheet.getByLabel("Server name").fill("edge-1");
      await sheet.getByText("EUR 4.60 per month").waitFor();
      await sheet.getByRole("button", { name: "Advanced" }).click();
      await sheet.getByLabel("Location").waitFor();
      if ((await sheet.getByLabel("Server type").inputValue()) !== "cx23") {
        throw new Error("the Hetzner server picker did not choose the offered type");
      }
      if (!(await sheet.getByRole("button", { name: "Review server" }).isEnabled())) {
        throw new Error("the complete Hetzner plan form is disabled");
      }
      const fits = await sheet.evaluate((el) => {
        const box = el.getBoundingClientRect();
        return el.scrollWidth <= el.clientWidth + 1 && box.left >= 0 && box.right <= innerWidth + 1;
      });
      if (!fits) throw new Error("the Hetzner plan sheet overflows at 390 px");
      step("Hetzner: the 390 px plan sheet shows the live price and its default location, type and image");
    } finally {
      await phone.close();
    }
  },
};
