-- Round 2 增量迁移脚本：补齐热路径缺失索引（ISSUE-015 / ISSUE-016）
-- 适用于已初始化 00001_init_p0_schema.sql 的存量 MySQL 实例（可幂等重复执行检查）。

CREATE INDEX IX_submission_user_status ON submission (user_id, status);
CREATE INDEX IX_outbox_token ON outbox_event (publish_token);
