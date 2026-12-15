// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  PLAN_REVIEW_DEFAULT_MAX_ROUNDS,
  isValidPlanReviewMaxRounds,
  readPlanReviewMaxRounds,
} from "./plan-review";

describe("readPlanReviewMaxRounds", () => {
  it("defaults to two rounds", () => {
    expect(PLAN_REVIEW_DEFAULT_MAX_ROUNDS).toBe(2);
    expect(readPlanReviewMaxRounds(undefined)).toBe(2);
    expect(readPlanReviewMaxRounds({})).toBe(2);
    expect(readPlanReviewMaxRounds({ plan_review: "3" })).toBe(2);
  });

  it("reads a saved cap and ignores one the server would refuse", () => {
    expect(readPlanReviewMaxRounds({ plan_review: { max_rounds: 4 } })).toBe(4);
    expect(readPlanReviewMaxRounds({ plan_review: { max_rounds: 0 } })).toBe(2);
    expect(readPlanReviewMaxRounds({ plan_review: { max_rounds: 99 } })).toBe(2);
    expect(readPlanReviewMaxRounds({ plan_review: { max_rounds: 2.5 } })).toBe(2);
  });
});

describe("isValidPlanReviewMaxRounds", () => {
  it("accepts whole numbers from 1 to 5", () => {
    expect([0, 1, 2, 5, 6, 1.5].map(isValidPlanReviewMaxRounds)).toEqual([
      false, true, true, true, false, false,
    ]);
  });
});
