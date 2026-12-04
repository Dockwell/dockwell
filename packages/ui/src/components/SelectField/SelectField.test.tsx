// SPDX-License-Identifier: AGPL-3.0-only

import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { SelectField } from "./SelectField";

const options = [
  { value: "a", label: "Production" },
  { value: "b", label: "Staging" },
];

describe("SelectField", () => {
  it("is a labelled native select", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    const { container } = render(
      <SelectField label="Environment" hint="Where it runs" options={options} onChange={onChange} />,
    );
    const select = screen.getByLabelText("Environment");
    expect(select).toHaveAccessibleDescription("Where it runs");
    await user.selectOptions(select, "b");
    expect(onChange).toHaveBeenCalled();
    await expectAccessible(container);
  });

  // #975: a project's name is a name, in any language the page is shown in; the review's M2: words in a mono select aren't.
  it("leaves names to no translation, option by option, and words to it", () => {
    const { rerender } = render(<SelectField label="Environment" names options={options} />);
    const environment = screen.getByRole("combobox", { name: "Environment" });
    expect(environment).not.toHaveAttribute("translate");
    expect(screen.getByRole("option", { name: "Production" })).toHaveAttribute("translate", "no");
    rerender(
      <SelectField
        label="Server"
        mono
        options={[
          { value: "", label: "Not set" },
          { value: "hz-1", label: "hz-1", name: true },
        ]}
      />,
    );
    expect(screen.getByRole("combobox", { name: "Server" })).not.toHaveAttribute("translate");
    expect(screen.getByRole("option", { name: "Not set" })).not.toHaveAttribute("translate");
    expect(screen.getByRole("option", { name: "hz-1" })).toHaveAttribute("translate", "no");
  });

  it("says what is wrong in place of its hint", () => {
    render(<SelectField label="Environment" hint="Where it runs" error="Choose one" options={options} />);
    const select = screen.getByLabelText("Environment");
    expect(select).toHaveAttribute("aria-invalid", "true");
    expect(select).toHaveAccessibleDescription("Choose one");
  });
});
