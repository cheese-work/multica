"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { api } from "@multica/core/api";
import { useCurrentWorkspace } from "@multica/core/paths";
import type { SearchIssueResult, SearchProjectResult } from "@multica/core/types";
import { isLocalSearchReady, searchIssues, searchProjects } from "@multica/core/search-index";

export interface SearchResults {
  /**
   * The trimmed query these rows answer. Rows outlive the query that fetched
   * them — they stay painted while the next request is in flight — so every
   * result set carries the question it is the answer to, and anything that can
   * act on a row checks that it still matches what the user typed.
   */
  query: string;
  issues: SearchIssueResult[];
  projects: SearchProjectResult[];
}

export const NO_RESULTS: SearchResults = { query: "", issues: [], projects: [] };

const TITLE_TIER_LIMIT = 8;
const FULL_SEARCH_DELAY_MS = 300;

/**
 * Whether a trimmed query is a full identifier in this workspace ("MUL-123").
 * The server answers those with one indexed read, so they skip the debounce;
 * a partial one ("MUL-") is among the costliest text searches and keeps it.
 */
export function isWorkspaceIdentifier(q: string, prefix: string | undefined): boolean {
  if (!prefix) return false;
  const head = `${prefix}-`;
  if (q.length <= head.length || q.slice(0, head.length).toUpperCase() !== head.toUpperCase()) return false;
  const digits = q.slice(head.length);
  return /^\d{1,9}$/.test(digits) && Number(digits) > 0;
}

/**
 * Issue (and optionally project) search for the palette. An empty query
 * clears the results without a request.
 *
 * Without the local index the search has two tiers (CHE-7337). The title tier
 * asks the server for title matches, newest first, on every keystroke. The full
 * ranked search follows after a pause (or `searchNow`, on Enter) and replaces
 * those rows in place; a title response that lands after it is dropped.
 */
export function useServerSearch(query: string, options: { projects: boolean }) {
  const [results, setResults] = useState<SearchResults>(NO_RESULTS);
  const [isLoading, setIsLoading] = useState(false);
  const withProjects = options.projects;
  const debounceRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const abortRef = useRef<AbortController | null>(null);
  const fullSearchRef = useRef<(() => Promise<void>) | null>(null);
  const q = query.trim();
  const issuePrefix = useCurrentWorkspace()?.issue_prefix;

  useEffect(() => {
    if (debounceRef.current) clearTimeout(debounceRef.current);
    if (abortRef.current) abortRef.current.abort();

    if (!q) {
      setResults(NO_RESULTS);
      setIsLoading(false);
      return;
    }

    setIsLoading(true);
    const controller = new AbortController();
    abortRef.current = controller;
    // The debounce spares the server a full ranked search per keystroke; the
    // local index and a full identifier answer in milliseconds, so they search at once.
    const immediate = isLocalSearchReady() || isWorkspaceIdentifier(q, issuePrefix);
    let fullDone = false;
    if (!immediate) {
      api
        .searchIssues({ q, limit: TITLE_TIER_LIMIT, include_closed: true, title_only: true, signal: controller.signal })
        .then((res) => {
          if (controller.signal.aborted || fullDone) return;
          // Projects arrive with the full search; the title tier owns issues only.
          setResults({ query: q, issues: res.issues, projects: [] });
        })
        .catch(() => {
          // The full search reports the failure; the title tier stays silent.
        });
    }
    const runFull = async () => {
      if (debounceRef.current) clearTimeout(debounceRef.current);
      fullSearchRef.current = null;
      try {
        const [issueRes, projectRes] = await Promise.all([
          searchIssues({ q, limit: 20, include_closed: true, signal: controller.signal }),
          withProjects
            ? searchProjects({ q, limit: 10, include_closed: true, include_archived: true, signal: controller.signal })
            : Promise.resolve({ projects: [] as SearchProjectResult[] }),
        ]);
        if (!controller.signal.aborted) {
          fullDone = true;
          setResults({ query: q, issues: issueRes.issues, projects: projectRes.projects });
          setIsLoading(false);
        }
      } catch {
        if (!controller.signal.aborted) {
          // Drop the previous query's rows rather than leaving them on screen
          // permanently greyed out: the request that would have replaced them
          // is never coming. The list falls through to the empty state.
          fullDone = true;
          setResults({ query: q, issues: [], projects: [] });
          setIsLoading(false);
        }
      }
    };
    fullSearchRef.current = runFull;
    debounceRef.current = setTimeout(runFull, immediate ? 0 : FULL_SEARCH_DELAY_MS);
  }, [q, withProjects, issuePrefix]);

  /** Runs the pending full search now instead of after the pause. */
  const searchNow = useCallback(() => void fullSearchRef.current?.(), []);

  useEffect(
    () => () => {
      if (debounceRef.current) clearTimeout(debounceRef.current);
      if (abortRef.current) abortRef.current.abort();
    },
    [],
  );

  // Rows answering an earlier query are still painted while the next request
  // is in flight — that is what keeps the list from strobing on every
  // keystroke — but they must not be actionable: cmdk re-selects the first
  // valid item whenever the input changes, so a live stale row turns the next
  // Enter into a jump to a result the user has already typed past.
  const stale = results.query !== q;
  return { results, isLoading, stale, searchNow };
}
