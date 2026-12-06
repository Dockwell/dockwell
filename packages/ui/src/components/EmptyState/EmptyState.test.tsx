// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { Button } from "../Button/Button";
import { EmptyState } from "./EmptyState";

describe("EmptyState", () => {
  it("renders title, description and action in the shared panel framing", async () => {
    const { container } = render(
      <EmptyState icon="globe" title="No websites yet" action={<Button size="lg">New website</Button>}>
        <p>Serve a folder or a PHP app.</p>
      </EmptyState>,
    );
    expect(screen.getByRole("heading", { level: 2, name: "No websites yet" })).toBeVisible();
    expect(screen.getByText("Serve a folder or a PHP app.")).toBeVisible();
    expect(screen.getByRole("button", { name: "New website" })).toBeVisible();
    expect(container.querySelector(".dw-empty-state")).toHaveClass("empty-state");
    await expectAccessible(container);
  });

  it("keeps the same resting panel framing when choices are shown (#1073, G5)", async () => {
    const { container } = render(
      <EmptyState
        icon="service"
        title="No apps yet"
        choices={
          <div>
            <Button>From the catalog</Button>
          </div>
        }
      />,
    );
    const root = container.querySelector(".dw-empty-state");
    expect(root).toHaveClass("empty-state", "has-choices");
    expect(container.querySelector(".dw-empty-state-choices")).toBeVisible();
    // Choices must not strip the panel's border or background.
    const css = readFileSync(resolve(__dirname, "EmptyState.css"), "utf8");
    expect(css).not.toMatch(/\.has-choices\s*\{[^}]*border:\s*0/);
    expect(css).not.toMatch(/\.has-choices\s*\{[^}]*background:\s*none/);
    await expectAccessible(container);
  });
});
