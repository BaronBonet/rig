-- +goose Up
alter table tasks add column submit_queued_prompt boolean not null default false;

-- +goose Down
alter table tasks drop column submit_queued_prompt;
