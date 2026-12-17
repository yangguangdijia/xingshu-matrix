-- 回滚 0009（迁移器只执行 *.up.sql，本文件供人工回滚使用）
ALTER TABLE bastion_sessions DROP COLUMN IF EXISTS recording_format;
ALTER TABLE bastion_sessions DROP COLUMN IF EXISTS recording_object;
DROP TABLE IF EXISTS bastion_session_watches;
DROP TABLE IF EXISTS bastion_file_transfers;
DROP TABLE IF EXISTS bastion_exec_approvals;
