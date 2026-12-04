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

  // #975: a project's name is a name, in any language the page is shown in.
  it("leaves names and machine values to no translation, and words to it", () => {
    const { rerender } = render(<SelectField label="Environment" names options={options} />);
    expect(screen.getByRole("combobox", { name: "Environment" })).toHaveAttribute("translate", "no");
    rerender(<SelectField label="Server" mono options={options} />);
    expect(screen.getByRole("combobox", { name: "Server" })).toHaveAttribute("translate", "no");
    rerender(<SelectField label="Restart policy" options={options} />);
    expect(screen.getByRole("combobox", { name: "Restart policy" })).not.toHaveAttribute("translate");
  });

  it("says what is wrong in place of its hint", () => {
    render(<SelectField label="Environment" hint="Where it runs" error="Choose one" options={options} />);
    const select = screen.getByLabelText("Environment");
    expect(select).toHaveAttribute("aria-invalid", "true");
    expect(select).toHaveAccessibleDescription("Choose one");
  });
});
