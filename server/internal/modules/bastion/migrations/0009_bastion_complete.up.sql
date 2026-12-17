-- v1.34 堡垒机补完：非交互执行的命令审批单（一次性）、文件传输记录、会话旁观记录、录像对象存储位置。

-- 非交互执行（POST /bastion/exec、MCP bastion_exec）命中 approve 规则时提交的审批单，通过后只能兑现一次。
CREATE TABLE IF NOT EXISTS bastion_exec_approvals (
    ticket_id  BIGINT PRIMARY KEY,
    user_id    BIGINT NOT NULL,
    session_id BIGINT,
    used_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 文件传输记录（SFTP 上传 / 下载 / 删除 / 重命名 / 建目录）。
CREATE TABLE IF NOT EXISTS bastion_file_transfers (
    id           BIGSERIAL PRIMARY KEY,
    session_id   BIGINT,
    user_id      BIGINT NOT NULL,
    username     TEXT NOT NULL DEFAULT '',
    asset_id     BIGINT NOT NULL,
    asset_name   TEXT NOT NULL DEFAULT '',
    account_id   BIGINT NOT NULL,
    account_user TEXT NOT NULL DEFAULT '',
    operation    TEXT NOT NULL CHECK (operation IN ('upload','download','mkdir','remove','rename')),
    path         TEXT NOT NULL,
    target_path  TEXT NOT NULL DEFAULT '',
    size         BIGINT NOT NULL DEFAULT 0,
    sha256       TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL CHECK (status IN ('success','failed','denied')),
    error        TEXT NOT NULL DEFAULT '',
    client_ip    TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_bastion_file_transfers_created ON bastion_file_transfers (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_bastion_file_transfers_session ON bastion_file_transfers (session_id);

-- 会话旁观记录：谁在什么时候只读旁观了哪个在线会话。
CREATE TABLE IF NOT EXISTS bastion_session_watches (
    id         BIGSERIAL PRIMARY KEY,
    session_id BIGINT NOT NULL,
    user_id    BIGINT NOT NULL,
    username   TEXT NOT NULL DEFAULT '',
    client_ip  TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_at   TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_bastion_session_watches_session ON bastion_session_watches (session_id);

-- 录像对象存储：非空表示录像已上传到对象存储（对象键），下载走预签名 URL。
ALTER TABLE bastion_sessions ADD COLUMN IF NOT EXISTS recording_object TEXT NOT NULL DEFAULT '';
-- RDP / VNC 会话（guacd 原生录像）
ALTER TABLE bastion_sessions ADD COLUMN IF NOT EXISTS recording_format TEXT NOT NULL DEFAULT 'asciicast';
