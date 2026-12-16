# Command Reference

Use `multica <command> --help` for the full flags and current syntax. Commands
below use the default workspace unless they accept an explicit workspace.

## Agent Skills

- `multica agent skills remove <agent-id> --skill-id <skill-id>` removes one
  assigned skill and preserves the agent's other skill assignments. Use
  `multica agent skills list <agent-id>` to inspect the assignments first.

## Attachments

- `multica attachment delete <attachment-id>` deletes an attachment you
  uploaded only when no comment or message references it. Referenced files are
  retained because their SHA-256 may be pinned by a review.

## Chat Wakeups

Chat wakeups restart this conversation when their condition or schedule fires.
Create and update them with `multica chat wakeup create` and
`multica chat wakeup update <wakeup-id>`. Both commands accept one condition or
one time/check schedule, a title, an instruction, and an expiry. `--every`
starts a periodic check; it does not send a reply when the check uses
`checkin`.

- `multica chat wakeup get <wakeup-id>` shows one wakeup in this conversation.
- `multica chat wakeup finish <wakeup-id>` ends a periodic check after the
  watched event happens.
- `multica chat wakeup checkin <wakeup-id> --note <text>` records a quiet
  periodic check when nothing needs the user's attention. The current turn's
  reply is not delivered, and the next check stays scheduled.

Use `multica chat wakeup list` to find wakeup IDs. Use `cancel` when the user
no longer needs the wakeup.

## Documentation Folders

- `multica doc folder list` lists workspace knowledge-base folders and their
  paths.
- `multica doc folder update <folder-id> --title <title>` renames a folder.
- `multica doc folder move <folder-id> --parent <folder-id|root>` moves a
  folder under another folder or to the top level. Folder IDs can be full IDs
  or unique prefixes; inspect the tree before moving folders.

## GitHub Repository Requests

`multica github repo-create --org <org> --name <name> --out <action.json>`
validates a repository request and writes an action file for
`multica decision request --action-file`. It does not create a repository.
Creation waits for the workspace owner's passkey approval. Only organizations
listed by `multica github repo-create --help` are accepted. The default
visibility is private. A public repository is publication and requires a
decision request with `--class publish`. Use `--dry-run` to print the action
without writing a file.

## Issue Auto-Close Checks

`multica issue close-check <issue>` reads the issue's auto-close predicates,
their values, the first predicate that does not hold, and the effective mode
and its source. It changes nothing. Pass `--activity <row-id>` to replay the
predicates from an `auto_close_skipped` timeline row, or `--output json` for
machine-readable output.

## Quick Actions

Quick actions are saved prompts that can post a comment to an issue and can
optionally target an agent or squad. Address an action by full UUID, UUID
prefix, or exact name. Management writes require a human member. Public actions
also require workspace owner/admin permission and a publicly-invocable target;
private actions belong to their creator.

- `multica quick-action list` lists actions. Add `--include-archived` to include
  archived actions.
- `multica quick-action get <id-or-name>` shows one action.
- `multica quick-action create --name <name> --prompt <text>` creates an
  action. Use `--agent` or `--squad` for an optional target, or omit both for
  a targetless action. Visibility defaults to private.
- `multica quick-action update <id-or-name>` changes only the fields supplied.
  Use `--clear-target` to remove its agent or squad target.
- `multica quick-action archive <id-or-name>` archives an action.
- `multica quick-action restore <id-or-name>` restores an archived action.
- `multica quick-action delete <id-or-name>` permanently deletes an action.
- `multica quick-action run <id-or-name> <issue-id>` posts its rendered
  comment through the normal comment trigger path. Use `--dry-run` to preview
  the comment without posting it.
