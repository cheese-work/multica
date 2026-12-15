import { CircleHelp } from "@multica/ui/icons";
import { ISSUE_CHIP_BOX_CLASS } from "./issue-chip-shell";

/**
 * Box shown for a bare issue key while its lookup is in flight. It wears the
 * resolved chip's shell and a neutral icon while the issue is unknown.
 *
 * Only a successful lookup turns the key into a link. A miss restores the text.
 */
export function IssueChipLoading({ identifier }: { identifier: string }) {
  return (
    <span className="inline align-middle">
      <span className="align-middle">
        <span
          data-issue-chip-loading=""
          aria-busy="true"
          className={ISSUE_CHIP_BOX_CLASS}
        >
          <CircleHelp aria-hidden="true" className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
          <span className="font-medium text-muted-foreground min-w-0 truncate">
            {identifier}
          </span>
        </span>
      </span>
    </span>
  );
}
