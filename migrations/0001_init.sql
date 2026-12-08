-- deepapps v1.0.0 初始 schema
-- 说明：生产与测试共用本文件（测试也跑它），避免 AutoMigrate 与手写 DDL 漂移。
-- 所有时间列存 UTC；枚举值见 SPEC_v1.0.0.md 第 2 节。

CREATE TABLE IF NOT EXISTS apps (
    id               TEXT    PRIMARY KEY,            -- app_ + 小写 ULID
    owner            INTEGER NOT NULL,               -- 属主用户 ID
    name             TEXT    NOT NULL,               -- 展示名 1..48
    slug             TEXT    NOT NULL,               -- 公网 URL 片段，全局唯一
    kind             TEXT    NOT NULL,               -- static / node / python / go
    status           TEXT    NOT NULL,               -- 见 SPEC 2.1
    revision         INTEGER NOT NULL DEFAULT 0,     -- 当前版本号，0 = 尚未构建
    image            TEXT    NOT NULL DEFAULT '',    -- 当前镜像名
    container_name   TEXT    NOT NULL DEFAULT '',    -- 容器名，创建时固定
    port             INTEGER NOT NULL DEFAULT 8080, -- 容器内监听端口
    memory_mb        INTEGER NOT NULL,               -- 内存上限（MB）
    cpu              REAL    NOT NULL,               -- CPU 上限（核）
    ttl_seconds      INTEGER NOT NULL,               -- TTL 秒数，0 = 不过期
    expires_at       DATETIME,                       -- 到期时刻，未运行为 NULL
    last_access_at   DATETIME,                       -- 最近观测到活动的时刻
    last_error       TEXT    NOT NULL DEFAULT '',    -- 最近失败原因
    created_at       DATETIME NOT NULL,
    updated_at       DATETIME NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_apps_slug        ON apps(slug);
CREATE UNIQUE INDEX IF NOT EXISTS uk_apps_owner_name  ON apps(owner, name);
CREATE INDEX        IF NOT EXISTS idx_apps_owner      ON apps(owner);
CREATE INDEX        IF NOT EXISTS idx_apps_status_exp ON apps(status, expires_at);
CREATE INDEX        IF NOT EXISTS idx_apps_container  ON apps(container_name);

CREATE TABLE IF NOT EXISTS builds (
    id           TEXT     PRIMARY KEY,               -- bld_ + 小写 ULID
    app_id       TEXT     NOT NULL,                  -- 所属应用
    revision     INTEGER  NOT NULL,                  -- 版本号，同 app 内从 1 递增
    status       TEXT     NOT NULL,                  -- 见 SPEC 2.2
    image        TEXT     NOT NULL DEFAULT '',       -- deepapps/<app_id>:r<N>
    source_bytes INTEGER  NOT NULL DEFAULT 0,        -- 源码字节数
    log_tail     TEXT     NOT NULL DEFAULT '',       -- 构建日志尾部（≤16KB）
    error        TEXT     NOT NULL DEFAULT '',       -- 失败原因
    started_at   DATETIME,                           -- 开始构建时刻
    finished_at  DATETIME,                           -- 结束时刻
    created_at   DATETIME NOT NULL,                  -- 上传源码时刻
    updated_at   DATETIME NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_builds_app_rev ON builds(app_id, revision);
CREATE INDEX        IF NOT EXISTS idx_builds_app    ON builds(app_id, revision DESC);
CREATE INDEX        IF NOT EXISTS idx_builds_status ON builds(status);

CREATE TABLE IF NOT EXISTS events (
    id              TEXT    PRIMARY KEY,             -- evt_ + 小写 ULID（= event_id）
    app_id          TEXT    NOT NULL,                -- 所属应用
    seq             INTEGER NOT NULL,                -- 每 app 单调递增
    type            TEXT    NOT NULL,                -- 见 SPEC 4.3
    payload         TEXT    NOT NULL,                -- 完整事件 JSON
    delivered_at    DATETIME,                        -- 投递成功时刻
    attempts        INTEGER NOT NULL DEFAULT 0,      -- 已尝试次数
    last_error      TEXT    NOT NULL DEFAULT '',     -- 最后一次投递错误
    next_attempt_at DATETIME,                        -- 下次可尝试时刻
    created_at      DATETIME NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS uk_events_app_seq ON events(app_id, seq);
CREATE INDEX        IF NOT EXISTS idx_events_pending ON events(delivered_at, next_attempt_at);
CREATE INDEX        IF NOT EXISTS idx_events_app     ON events(app_id, seq DESC);
