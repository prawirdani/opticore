-- +goose Up
-- download_test and upload_test are the TR-143 transfer diagnostics. They wait
-- for 8 DIAGNOSTICS COMPLETE like ping.
ALTER TABLE tasks DROP CONSTRAINT tasks_name_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_name_check
  CHECK (name IN ('get','set','add_object','delete_object','reboot','reset',
                  'download','ping','revert','download_test','upload_test'));

-- +goose Down
DELETE FROM tasks WHERE name IN ('download_test','upload_test');
ALTER TABLE tasks DROP CONSTRAINT tasks_name_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_name_check
  CHECK (name IN ('get','set','add_object','delete_object','reboot','reset',
                  'download','ping','revert'));
