import { parseField } from "./types";
import type { Field, RenderedSpec } from "./types";

export type FieldGroup = { id?: string; title?: string; fields: Field[] };

export function groupFields({ groups, fields }: Pick<RenderedSpec, "groups" | "fields">): FieldGroup[] {
  const ordered = groups.map(group => ({ ...group, fields: [] as Field[] }));
  const byID = new Map(ordered.map(group => [group.id, group]));
  const ungrouped: Field[] = [];

  for (const raw of fields) {
    const group = byID.get(raw.group);
    (group?.fields ?? ungrouped).push(parseField(raw));
  }

  const populated: FieldGroup[] = ordered.filter(group => group.fields.length > 0);
  if (ungrouped.length > 0) {
    populated.push({ fields: ungrouped });
  }
  return populated;
}
