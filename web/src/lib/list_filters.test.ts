import { describe, expect, test } from "bun:test";
import {
  activePreset,
  hasActiveFilters,
  toCategoriesArg,
  toKeyedArg,
  toStatusesArg,
  validateListSearch,
} from "./list_filters";

describe("list_filters", () => {
  test("validates and normalizes URL search params", () => {
    expect(
      validateListSearch({
        q: "123",
        tag: "auth",
        status: "active",
        category: "plan,analysis",
        keyed: "all",
      }),
    ).toEqual({
      q: "123",
      tag: "auth",
      status: undefined,
      category: "artifacts",
      keyed: undefined,
    });

    expect(
      validateListSearch({
        status: "bogus",
        category: "nope",
        keyed: "invalid",
      }),
    ).toEqual({
      q: undefined,
      tag: undefined,
      status: undefined,
      category: undefined,
      keyed: undefined,
    });
  });

  test("maps status, category, and keyed params to Connect request fields", () => {
    expect(toStatusesArg(undefined)).toEqual([]);
    expect(toStatusesArg("active")).toEqual([]);
    expect(toStatusesArg("archived")).toEqual(["archived"]);
    expect(toStatusesArg("superseded")).toEqual(["superseded"]);
    expect(toStatusesArg("all")).toEqual(["active", "archived", "superseded"]);

    expect(toCategoriesArg(undefined)).toEqual([]);
    expect(toCategoriesArg("artifacts")).toEqual(["plan", "analysis"]);
    expect(toCategoriesArg("decision")).toEqual(["decision"]);
    expect(toCategoriesArg("fact,bogus,plan")).toEqual(["fact", "plan"]);

    expect(toKeyedArg(undefined)).toBe("");
    expect(toKeyedArg("keyed")).toBe("keyed");
    expect(toKeyedArg("unkeyed")).toBe("unkeyed");
    expect(toKeyedArg("other")).toBe("");
  });

  test("identifies active scope presets and filter presence", () => {
    expect(activePreset({})).toBe("all");
    expect(activePreset({ keyed: "keyed" })).toBe("index");
    expect(activePreset({ category: "artifacts" })).toBe("artifacts");
    expect(activePreset({ category: "plan" })).toBeNull();
    expect(activePreset({ keyed: "keyed", category: "artifacts" })).toBeNull();

    expect(hasActiveFilters({})).toBe(false);
    expect(hasActiveFilters({ q: "hello" })).toBe(false);
    expect(hasActiveFilters({ status: "archived" })).toBe(true);
    expect(hasActiveFilters({ keyed: "keyed" })).toBe(true);
  });
});
