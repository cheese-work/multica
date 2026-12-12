-- name: GetWorkflowFailoverDBTime :one
SELECT now()::timestamptz AS db_now;
