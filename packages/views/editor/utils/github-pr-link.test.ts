import { describe, expect, it } from "vitest";
import { isPullRequestChipLabel, parseGitHubPullRequestLink } from "./link-handler";

describe("parseGitHubPullRequestLink", () => {
  it("parses a PR URL, with or without a trailing slash", () => {
    const want = { owner: "cheese-work", repo: "multica", number: 1092 };
    expect(parseGitHubPullRequestLink("https://github.com/cheese-work/multica/pull/1092")).toEqual(want);
    expect(parseGitHubPullRequestLink("https://github.com/cheese-work/multica/pull/1092/")).toEqual(want);
  });
  it.each([
    "https://github.com/cheese-work/multica/pull/1092/files",
    "https://github.com/cheese-work/multica/pull/1092#issuecomment-1",
    "https://github.com/cheese-work/multica/pull/1092?diff=split",
    "https://github.com/cheese-work/multica/pulls",
    "https://github.com/cheese-work/multica/issues/12",
    "https://github.com/cheese-work/multica/pull/0",
    "http://github.com/cheese-work/multica/pull/1",
    "https://evil.example/cheese-work/multica/pull/1",
    "https://github.com.evil.example/a/b/pull/1",
    "not a url",
  ])("rejects %s", (href) => {
    expect(parseGitHubPullRequestLink(href)).toBeNull();
  });
});

describe("isPullRequestChipLabel", () => {
  const pr = { owner: "a", repo: "b", number: 7 };
  const href = "https://github.com/a/b/pull/7";
  it("accepts the URL, `PR #N` and `#N`", () => {
    for (const l of [href, "PR #7", "#7"]) expect(isPullRequestChipLabel(l, href, pr)).toBe(true);
  });
  it("keeps authored labels and mismatched numbers as links", () => {
    for (const l of ["see this", "PR #8", "#70", undefined]) expect(isPullRequestChipLabel(l, href, pr)).toBe(false);
  });
});
