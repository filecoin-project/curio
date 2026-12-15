-- Task most recently scheduled for the row. It is kept after the task ends,
-- so the task's attempts can be found in harmony_task_history.
ALTER TABLE pdp_delete_data_set
    ADD COLUMN IF NOT EXISTS last_task_id BIGINT;
