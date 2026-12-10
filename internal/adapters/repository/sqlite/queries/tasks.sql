-- name: CreateTask :exec
insert into tasks (
  id, slug, prompt, display_name, repo_root, repo_name, branch_name,
  worktree_path, tmux_session, provider, model, reasoning_level,
  creation_status, creation_step, creation_error, created_at, updated_at,
  parent_task_id, submit_queued_prompt
) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: DeleteTask :exec
delete from tasks
where id = ?;

-- name: UpdateTask :exec
update tasks set
  slug = ?,
  prompt = ?,
  display_name = ?,
  repo_root = ?,
  repo_name = ?,
  branch_name = ?,
  worktree_path = ?,
  tmux_session = ?,
  provider = ?,
  model = ?,
  reasoning_level = ?,
  creation_status = ?,
  creation_step = ?,
  creation_error = ?,
  submit_queued_prompt = ?,
  created_at = ?,
  updated_at = ?
where id = ?;

-- name: ListTasks :many
select
  id, slug, prompt, display_name, repo_root, repo_name, branch_name,
  worktree_path, tmux_session, provider, model, reasoning_level,
  creation_status, creation_step, creation_error, created_at, updated_at,
  parent_task_id, submit_queued_prompt
from tasks
order by created_at asc;
