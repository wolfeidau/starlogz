export const INSIGHT_CATEGORIES = [
  "fact",
  "decision",
  "insight",
  "preference",
  "context",
  "general",
  "plan",
  "analysis",
] as const;

const KNOWN_CATEGORIES = new Set<string>(INSIGHT_CATEGORIES);
const KNOWN_STATUSES = new Set(["active", "archived", "superseded", "all"]);
const KNOWN_KEYED = new Set(["keyed", "unkeyed"]);

export type ListSearchParams = {
  q?: string;
  tag?: string;
  status?: string;
  category?: string;
  keyed?: string;
};

export type ListPreset = "all" | "index" | "artifacts" | null;

function optionalString(value: unknown): string | undefined {
  return typeof value === "string" && value !== "" ? value : undefined;
}

function normalizeStatus(value: unknown): string | undefined {
  const s = optionalString(value);
  if (!s || s === "active") return undefined;
  return KNOWN_STATUSES.has(s) ? s : undefined;
}

function normalizeCategory(value: unknown): string | undefined {
  const s = optionalString(value);
  if (!s) return undefined;
  if (s === "artifacts") return "artifacts";
  const parts = s
    .split(",")
    .map((part) => part.trim())
    .filter((part) => KNOWN_CATEGORIES.has(part));
  if (parts.length === 0) return undefined;
  const unique = [...new Set(parts)];
  if (
    unique.length === 2 &&
    unique.includes("plan") &&
    unique.includes("analysis")
  ) {
    return "artifacts";
  }
  return unique.join(",");
}

function normalizeKeyed(value: unknown): string | undefined {
  const s = optionalString(value);
  if (!s || s === "all") return undefined;
  return KNOWN_KEYED.has(s) ? s : undefined;
}

export function validateListSearch(
  search: Record<string, unknown>,
): ListSearchParams {
  return {
    q: optionalString(search.q),
    tag: optionalString(search.tag),
    status: normalizeStatus(search.status),
    category: normalizeCategory(search.category),
    keyed: normalizeKeyed(search.keyed),
  };
}

export function preserveListSearch(
  search: Partial<ListSearchParams>,
): ListSearchParams {
  return {
    q: search.q,
    tag: search.tag,
    status: search.status,
    category: search.category,
    keyed: search.keyed,
  };
}

export function toStatusesArg(status?: string): string[] {
  if (!status || status === "active") return [];
  if (status === "all") return ["active", "archived", "superseded"];
  return KNOWN_STATUSES.has(status) ? [status] : [];
}

export function toCategoriesArg(category?: string): string[] {
  if (!category) return [];
  if (category === "artifacts") return ["plan", "analysis"];
  return category
    .split(",")
    .map((part) => part.trim())
    .filter((part) => KNOWN_CATEGORIES.has(part));
}

export function toKeyedArg(keyed?: string): string {
  return keyed && KNOWN_KEYED.has(keyed) ? keyed : "";
}

export function activePreset(filters: {
  category?: string;
  keyed?: string;
}): ListPreset {
  if (!filters.category && !filters.keyed) return "all";
  if (filters.keyed === "keyed" && !filters.category) return "index";
  if (filters.category === "artifacts" && !filters.keyed) return "artifacts";
  return null;
}

export function hasActiveFilters(filters: ListSearchParams): boolean {
  return Boolean(
    filters.tag || filters.status || filters.category || filters.keyed,
  );
}
