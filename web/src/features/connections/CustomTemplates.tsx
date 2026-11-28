// SPDX-License-Identifier: AGPL-3.0-only

import { ConnectionCustomType } from "@dockwell/api";
import { Button, SelectField, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";

export const customFieldName = /^[A-Za-z][A-Za-z0-9_-]{0,63}$/;
export const customEnvName = /^[A-Za-z_][A-Za-z0-9_]{0,254}$/;
export const maxCustomFileSize = 64 * 1024;

export type Template = { id: number; alias: string; text: string; urlParts: boolean };
type Fields = readonly { name: string; type: ConnectionCustomType; value: string }[];
const bytes = (value: string) => new TextEncoder().encode(value).byteLength;
const partsOf = (text: string) => text.match(/\{\{|\}\}|\{[^{}]*\}|[^{}]+|[{}]/g) ?? [];

export function boundedTemplateFields(templates: readonly Template[]): Set<string> {
  const names = templates.flatMap(({ text }) =>
    partsOf(text)
      .filter((part) => part.startsWith("{") && part.endsWith("}"))
      .map((part) => part.slice(1, -1)),
  );
  return new Set(names.filter((name) => customFieldName.test(name)));
}

function encodePart(value: string): string {
  return encodeURIComponent(value).replace(/[!'()*]/g, (ch) => `%${ch.charCodeAt(0).toString(16).toUpperCase()}`);
}

function templatePreview(
  template: Template,
  fields: Fields,
  bounded: ReadonlySet<string>,
  showPlain: boolean,
): { preview?: string; tooLarge?: boolean; literal?: boolean } {
  if (bytes(template.text) > 4096 || template.text.includes("\0")) return {};
  let names = 0;
  let size = 0;
  let literal = false;
  const output: string[] = [];
  for (const part of partsOf(template.text)) {
    if (part === "{{" || part === "}}") {
      output.push(part.charAt(0));
      size++;
    } else if (part.startsWith("{")) {
      const name = part.slice(1, -1);
      const field = fields.find((f) => f.name.trim() === name);
      if (!customFieldName.test(name) || !field || field.type === ConnectionCustomType.FILE) return {};
      const value = showPlain ? field.value : part;
      output.push(
        field.type === ConnectionCustomType.SECRET
          ? "••••"
          : showPlain && template.urlParts
            ? encodePart(value)
            : value,
      );
      size += (bounded.has(name) ? 4096 : 65_536) * (template.urlParts ? 3 : 1);
      names++;
    } else if (part === "}") {
      return {};
    } else {
      size += bytes(part);
      literal ||= part.trim().length >= 16;
      output.push(part);
    }
  }
  if (names === 0) return { literal };
  return size > 120 * 1024 ? { literal, tooLarge: true } : { literal, preview: output.join("") };
}

export function templatesFrom(values?: Record<string, string>, urlParts: readonly string[] = []): Template[] {
  return Object.entries(values ?? {}).map(([alias, text], id) => ({
    id,
    alias,
    text,
    urlParts: urlParts.includes(alias),
  }));
}

export function templateValues(templates: readonly Template[]) {
  return {
    values: Object.fromEntries(templates.map(({ alias, text }) => [alias, text])),
    urlParts: templates.filter((row) => row.urlParts).map((row) => row.alias),
  };
}

export function validTemplates(templates: readonly Template[], fields: Fields, bounded: ReadonlySet<string>): boolean {
  return (
    new Set(templates.map(({ alias }) => alias)).size === templates.length &&
    templates.every(
      (row) => customEnvName.test(row.alias) && templatePreview(row, fields, bounded, false).preview !== undefined,
    )
  );
}

export function CustomTemplates({
  templates,
  fields,
  showPlain,
  bounded,
  editing = false,
  nameError,
  onChange,
}: {
  templates: Template[];
  fields: Fields;
  showPlain: boolean;
  bounded: ReadonlySet<string>;
  editing?: boolean;
  nameError?: (name: string) => string | undefined;
  onChange: (next: Template[]) => void;
}) {
  const { t } = useLingui();
  const fieldExample = "{field}";

  function update(id: number, edit: Partial<Template>) {
    onChange(templates.map((row) => (row.id === id ? { ...row, ...edit } : row)));
  }

  return (
    <fieldset className="custom-connection-fields">
      <legend>
        <Trans>Templates</Trans>
      </legend>
      {templates.map((row, index) => {
        const { id, alias, text, urlParts } = row;
        const { preview, tooLarge, literal } = templatePreview(row, fields, bounded, showPlain);
        return (
          <div className="custom-connection-field" key={id}>
            <TextField
              label={t`Template ${index + 1} environment name`}
              value={alias}
              error={nameError?.(alias)}
              mono
              onChange={(event) => update(id, { alias: event.target.value })}
            />
            <TextField
              label={t`Template ${index + 1}`}
              value={text}
              mono
              maxLength={4096}
              hint={t`Use ${fieldExample} for a field and double braces for literal braces.`}
              error={
                tooLarge
                  ? t`This template could be too large. Use fewer fields or save a template on the connection.`
                  : text && preview === undefined
                    ? t`Use existing fields and pair the braces.`
                    : undefined
              }
              onChange={(event) => update(id, { text: event.target.value })}
            />
            <SelectField
              label={t`Template ${index + 1} encoding`}
              value={urlParts ? "url" : "none"}
              options={[
                { value: "none", label: t`None` },
                { value: "url", label: t`URL part` },
              ]}
              onChange={(event) => update(id, { urlParts: event.target.value === "url" })}
            />
            {preview !== undefined ? (
              <output className="custom-template-preview" aria-label={t`Template preview`}>
                {preview}
              </output>
            ) : (
              <span />
            )}
            {editing && literal ? (
              <p className="custom-connection-hint">
                <Trans>Literal text is visible to every project that can link.</Trans>
              </p>
            ) : null}
            <div className="custom-connection-actions">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                icon="trash"
                aria-label={t`Remove template ${index + 1}`}
                onClick={() => onChange(templates.filter((row) => row.id !== id))}
              />
            </div>
          </div>
        );
      })}
      <Button
        type="button"
        variant="secondary"
        size="sm"
        icon="plus"
        disabled={templates.length >= 32}
        onClick={() =>
          onChange([...templates, { id: (templates.at(-1)?.id ?? -1) + 1, alias: "", text: "", urlParts: false }])
        }
      >
        <Trans>Add template</Trans>
      </Button>
    </fieldset>
  );
}
