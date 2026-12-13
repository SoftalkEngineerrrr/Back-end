-- 在线编程评测与考试平台 P0 完整数据库初始化脚本（严格对应 §5.1–§5.3.16）
-- 引擎: InnoDB | 字符集: utf8mb4 | 事务隔离级别: READ COMMITTED | 时间统一 UTC DATETIME(3)

CREATE TABLE IF NOT EXISTS app_user (
    id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    username       VARCHAR(64)     NOT NULL,
    display_name   VARCHAR(64)     NOT NULL,
    password_hash  VARCHAR(255)    NOT NULL,
    role           VARCHAR(16)     NOT NULL,
    status         VARCHAR(16)     NOT NULL DEFAULT 'ACTIVE',
    last_submit_at DATETIME(3)     NULL,
    created_at     DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at     DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY UQ_user_username (username),
    KEY IX_user_role_status (role, status),
    CONSTRAINT chk_user_role CHECK (role IN ('STUDENT', 'TEACHER', 'ADMIN')),
    CONSTRAINT chk_user_status CHECK (status IN ('ACTIVE', 'DISABLED'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS web_session (
    id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    token_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    user_id    BIGINT UNSIGNED NOT NULL,
    expires_at DATETIME(3)     NOT NULL,
    revoked_at DATETIME(3)     NULL,
    created_at DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY UQ_session_token (token_hash),
    KEY IX_session_user (user_id, revoked_at),
    KEY IX_session_expiry (expires_at),
    CONSTRAINT fk_session_user FOREIGN KEY (user_id) REFERENCES app_user (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS problem (
    id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    title              VARCHAR(200)    NOT NULL,
    owner_id           BIGINT UNSIGNED NOT NULL,
    visibility         VARCHAR(16)     NOT NULL DEFAULT 'PRIVATE',
    status             VARCHAR(16)     NOT NULL DEFAULT 'ACTIVE',
    current_version_id BIGINT UNSIGNED NULL,
    created_at         DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY IX_problem_list (visibility, status, id),
    KEY IX_problem_owner (owner_id, id),
    KEY IX_problem_current_version (current_version_id),
    CONSTRAINT fk_problem_owner FOREIGN KEY (owner_id) REFERENCES app_user (id) ON DELETE RESTRICT,
    CONSTRAINT chk_problem_visibility CHECK (visibility IN ('PUBLIC', 'PRIVATE')),
    CONSTRAINT chk_problem_status CHECK (status IN ('ACTIVE', 'ARCHIVED'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS problem_version (
    id                       BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    problem_id               BIGINT UNSIGNED NOT NULL,
    version_no               INT UNSIGNED    NOT NULL,
    statement_md             MEDIUMTEXT      NOT NULL,
    difficulty               VARCHAR(16)     NOT NULL DEFAULT 'MEDIUM',
    status                   VARCHAR(20)     NOT NULL DEFAULT 'DRAFT',
    revision                 INT UNSIGNED    NOT NULL DEFAULT 0,
    checker_type             VARCHAR(16)     NOT NULL DEFAULT 'TOKENS',
    time_limit_ms            INT UNSIGNED    NOT NULL DEFAULT 1000,
    wall_limit_ms            INT UNSIGNED    NOT NULL DEFAULT 3000,
    memory_limit_kb          INT UNSIGNED    NOT NULL DEFAULT 262144,
    output_limit_bytes       INT UNSIGNED    NOT NULL DEFAULT 1048576,
    content_hash             CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
    validation_submission_id BIGINT UNSIGNED NULL,
    created_at               DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    ready_at                 DATETIME(3)     NULL,
    PRIMARY KEY (id),
    UNIQUE KEY UQ_problem_version (problem_id, version_no),
    KEY IX_version_state (status, id),
    KEY IX_version_validation_sub (validation_submission_id),
    CONSTRAINT fk_version_problem FOREIGN KEY (problem_id) REFERENCES problem (id) ON DELETE RESTRICT,
    CONSTRAINT chk_version_no CHECK (version_no >= 1),
    CONSTRAINT chk_version_difficulty CHECK (difficulty IN ('EASY', 'MEDIUM', 'HARD')),
    CONSTRAINT chk_version_status CHECK (status IN ('DRAFT', 'VALIDATING', 'READY')),
    CONSTRAINT chk_version_checker CHECK (checker_type IN ('EXACT', 'TOKENS')),
    CONSTRAINT chk_version_time CHECK (time_limit_ms BETWEEN 100 AND 3000),
    CONSTRAINT chk_version_wall CHECK (wall_limit_ms >= time_limit_ms AND wall_limit_ms <= 5000),
    CONSTRAINT chk_version_mem CHECK (memory_limit_kb BETWEEN 65536 AND 262144),
    CONSTRAINT chk_version_out CHECK (output_limit_bytes BETWEEN 1024 AND 1048576)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

ALTER TABLE problem
    ADD CONSTRAINT fk_problem_current_version FOREIGN KEY (current_version_id) REFERENCES problem_version (id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS test_case (
    id                 BIGINT UNSIGNED   NOT NULL AUTO_INCREMENT,
    problem_version_id BIGINT UNSIGNED   NOT NULL,
    ordinal            SMALLINT UNSIGNED NOT NULL,
    is_sample          BOOLEAN           NOT NULL DEFAULT FALSE,
    input_key          VARCHAR(255)      NOT NULL,
    expected_key       VARCHAR(255)      NOT NULL,
    input_hash         CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    expected_hash      CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    input_bytes        INT UNSIGNED      NOT NULL,
    expected_bytes     INT UNSIGNED      NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY UQ_case_order (problem_version_id, ordinal),
    CONSTRAINT fk_case_version FOREIGN KEY (problem_version_id) REFERENCES problem_version (id) ON DELETE RESTRICT,
    CONSTRAINT chk_case_ordinal CHECK (ordinal BETWEEN 1 AND 10),
    CONSTRAINT chk_case_in_bytes CHECK (input_bytes <= 1048576),
    CONSTRAINT chk_case_exp_bytes CHECK (expected_bytes <= 1048576)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS paper (
    id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    owner_id   BIGINT UNSIGNED NOT NULL,
    title      VARCHAR(200)    NOT NULL,
    status     VARCHAR(16)     NOT NULL DEFAULT 'DRAFT',
    revision   INT UNSIGNED    NOT NULL DEFAULT 0,
    created_at DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    sealed_at  DATETIME(3)     NULL,
    PRIMARY KEY (id),
    KEY IX_paper_owner (owner_id, id),
    CONSTRAINT fk_paper_owner FOREIGN KEY (owner_id) REFERENCES app_user (id) ON DELETE RESTRICT,
    CONSTRAINT chk_paper_status CHECK (status IN ('DRAFT', 'SEALED'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS paper_item (
    id                 BIGINT UNSIGNED   NOT NULL AUTO_INCREMENT,
    paper_id           BIGINT UNSIGNED   NOT NULL,
    problem_version_id BIGINT UNSIGNED   NOT NULL,
    ordinal            SMALLINT UNSIGNED NOT NULL,
    full_score         DECIMAL(8, 2)     NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY UQ_paper_order (paper_id, ordinal),
    UNIQUE KEY UQ_paper_version (paper_id, problem_version_id),
    KEY IX_paper_item_version (problem_version_id),
    CONSTRAINT fk_paper_item_paper FOREIGN KEY (paper_id) REFERENCES paper (id) ON DELETE RESTRICT,
    CONSTRAINT fk_paper_item_version FOREIGN KEY (problem_version_id) REFERENCES problem_version (id) ON DELETE RESTRICT,
    CONSTRAINT chk_paper_item_ordinal CHECK (ordinal BETWEEN 1 AND 20),
    CONSTRAINT chk_paper_item_score CHECK (full_score > 0 AND full_score <= 1000)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS exam (
    id                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    owner_id            BIGINT UNSIGNED NOT NULL,
    paper_id            BIGINT UNSIGNED NOT NULL,
    title               VARCHAR(200)    NOT NULL,
    state               VARCHAR(16)     NOT NULL DEFAULT 'DRAFT',
    start_at            DATETIME(3)     NOT NULL,
    end_at              DATETIME(3)     NOT NULL,
    environment_digest  VARCHAR(128)    NOT NULL,
    allowed_languages   JSON            NOT NULL,
    feedback_policy     VARCHAR(24)     NOT NULL DEFAULT 'VERDICT_ONLY',
    grades_published_at DATETIME(3)     NULL,
    created_at          DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY IX_exam_owner (owner_id, id),
    KEY IX_exam_schedule (state, start_at, end_at),
    KEY IX_exam_paper (paper_id),
    CONSTRAINT fk_exam_owner FOREIGN KEY (owner_id) REFERENCES app_user (id) ON DELETE RESTRICT,
    CONSTRAINT fk_exam_paper FOREIGN KEY (paper_id) REFERENCES paper (id) ON DELETE RESTRICT,
    CONSTRAINT chk_exam_state CHECK (state IN ('DRAFT', 'SCHEDULED', 'RUNNING', 'GRADING', 'CLOSED', 'CANCELED')),
    CONSTRAINT chk_exam_window CHECK (end_at > start_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS exam_member (
    id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    exam_id    BIGINT UNSIGNED NOT NULL,
    user_id    BIGINT UNSIGNED NOT NULL,
    created_at DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY UQ_exam_member (exam_id, user_id),
    KEY IX_member_user (user_id, exam_id),
    CONSTRAINT fk_member_exam FOREIGN KEY (exam_id) REFERENCES exam (id) ON DELETE RESTRICT,
    CONSTRAINT fk_member_user FOREIGN KEY (user_id) REFERENCES app_user (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS exam_record (
    id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    exam_id     BIGINT UNSIGNED NOT NULL,
    user_id     BIGINT UNSIGNED NOT NULL,
    joined_at   DATETIME(3)     NULL,
    total_score DECIMAL(8, 2)   NULL,
    created_at  DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY UQ_exam_record (exam_id, user_id),
    KEY IX_record_user (user_id, exam_id),
    CONSTRAINT fk_record_exam FOREIGN KEY (exam_id) REFERENCES exam (id) ON DELETE RESTRICT,
    CONSTRAINT fk_record_user FOREIGN KEY (user_id) REFERENCES app_user (id) ON DELETE RESTRICT,
    CONSTRAINT chk_record_score CHECK (total_score IS NULL OR (total_score >= 0 AND total_score <= 10000))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS submission (
    id                   BIGINT UNSIGNED  NOT NULL AUTO_INCREMENT,
    user_id              BIGINT UNSIGNED  NOT NULL,
    context_type         VARCHAR(16)      NOT NULL,
    problem_version_id   BIGINT UNSIGNED  NOT NULL,
    exam_record_id       BIGINT UNSIGNED  NULL,
    paper_item_id        BIGINT UNSIGNED  NULL,
    language             VARCHAR(16)      NOT NULL,
    source_code          MEDIUMTEXT       NOT NULL,
    source_hash          CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    idempotency_key      CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    request_hash         CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    environment_digest   VARCHAR(128)     NOT NULL,
    version_content_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    status               VARCHAR(16)      NOT NULL DEFAULT 'QUEUED',
    active_attempt_id    BIGINT UNSIGNED  NULL,
    final_verdict        VARCHAR(20)      NULL,
    retry_count          TINYINT UNSIGNED NOT NULL DEFAULT 0,
    retry_at             DATETIME(3)      NULL,
    accepted_at          DATETIME(3)      NOT NULL,
    finished_at          DATETIME(3)      NULL,
    updated_at           DATETIME(3)      NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY UQ_submission_idempotency (user_id, idempotency_key),
    KEY IX_submission_user (user_id, id, accepted_at),
    KEY IX_submission_user_status (user_id, status),
    KEY IX_submission_status (status, updated_at, id),
    KEY IX_submission_retry (status, retry_at),
    KEY IX_submission_exam (exam_record_id, paper_item_id, status),
    KEY IX_submission_version (problem_version_id),
    KEY IX_submission_active_attempt (active_attempt_id),
    CONSTRAINT fk_submission_user FOREIGN KEY (user_id) REFERENCES app_user (id) ON DELETE RESTRICT,
    CONSTRAINT fk_submission_version FOREIGN KEY (problem_version_id) REFERENCES problem_version (id) ON DELETE RESTRICT,
    CONSTRAINT fk_submission_exam_record FOREIGN KEY (exam_record_id) REFERENCES exam_record (id) ON DELETE RESTRICT,
    CONSTRAINT fk_submission_paper_item FOREIGN KEY (paper_item_id) REFERENCES paper_item (id) ON DELETE RESTRICT,
    CONSTRAINT chk_submission_context CHECK (
        (context_type = 'EXAM' AND exam_record_id IS NOT NULL AND paper_item_id IS NOT NULL)
        OR (context_type IN ('PRACTICE', 'VALIDATION') AND exam_record_id IS NULL AND paper_item_id IS NULL)
    ),
    CONSTRAINT chk_submission_status CHECK (status IN ('QUEUED', 'RUNNING', 'RETRY_WAIT', 'FINISHED', 'FAILED'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

ALTER TABLE problem_version
    ADD CONSTRAINT fk_version_validation_sub FOREIGN KEY (validation_submission_id) REFERENCES submission (id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS judge_attempt (
    id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    submission_id    BIGINT UNSIGNED NOT NULL,
    attempt_no       INT UNSIGNED    NOT NULL,
    status           VARCHAR(16)     NOT NULL DEFAULT 'CREATED',
    phase            VARCHAR(16)     NULL,
    worker_id        VARCHAR(64)     NULL,
    lease_token_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
    lease_until      DATETIME(3)     NULL,
    verdict          VARCHAR(20)     NULL,
    infra_error_code VARCHAR(64)     NULL,
    report_hash      CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
    compile_log      TEXT            NULL,
    created_at       DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    started_at       DATETIME(3)     NULL,
    finished_at      DATETIME(3)     NULL,
    last_dispatch_at DATETIME(3)     NULL,
    PRIMARY KEY (id),
    UNIQUE KEY UQ_attempt_no (submission_id, attempt_no),
    KEY IX_attempt_lease (status, lease_until),
    KEY IX_attempt_dispatch (status, last_dispatch_at),
    CONSTRAINT fk_attempt_submission FOREIGN KEY (submission_id) REFERENCES submission (id) ON DELETE RESTRICT,
    CONSTRAINT chk_attempt_no CHECK (attempt_no >= 1),
    CONSTRAINT chk_attempt_status CHECK (status IN ('CREATED', 'LEASED', 'SUCCEEDED', 'INFRA_FAILED', 'EXPIRED'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

ALTER TABLE submission
    ADD CONSTRAINT fk_submission_active_attempt FOREIGN KEY (active_attempt_id) REFERENCES judge_attempt (id) ON DELETE RESTRICT;

CREATE TABLE IF NOT EXISTS case_result (
    id                    BIGINT UNSIGNED   NOT NULL AUTO_INCREMENT,
    judge_attempt_id      BIGINT UNSIGNED   NOT NULL,
    test_case_id          BIGINT UNSIGNED   NOT NULL,
    verdict               VARCHAR(20)       NOT NULL,
    cpu_ms                INT UNSIGNED      NOT NULL DEFAULT 0,
    wall_ms               INT UNSIGNED      NOT NULL DEFAULT 0,
    memory_kb             INT UNSIGNED      NOT NULL DEFAULT 0,
    exit_code             INT               NULL,
    term_signal           SMALLINT UNSIGNED NULL,
    output_hash           CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
    sample_output_preview TEXT              NULL,
    PRIMARY KEY (id),
    UNIQUE KEY UQ_case_result (judge_attempt_id, test_case_id),
    KEY IX_case_result_tc (test_case_id),
    CONSTRAINT fk_case_result_attempt FOREIGN KEY (judge_attempt_id) REFERENCES judge_attempt (id) ON DELETE RESTRICT,
    CONSTRAINT fk_case_result_tc FOREIGN KEY (test_case_id) REFERENCES test_case (id) ON DELETE RESTRICT,
    CONSTRAINT chk_case_result_verdict CHECK (verdict IN ('AC', 'WA', 'TLE', 'MLE', 'RE', 'OLE'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS outbox_event (
    id                  BIGINT UNSIGNED   NOT NULL AUTO_INCREMENT,
    judge_attempt_id    BIGINT UNSIGNED   NOT NULL,
    event_type          VARCHAR(32)       NOT NULL DEFAULT 'JUDGE_REQUESTED',
    schema_version      SMALLINT UNSIGNED NOT NULL DEFAULT 1,
    status              VARCHAR(16)       NOT NULL DEFAULT 'PENDING',
    publish_attempts    INT UNSIGNED      NOT NULL DEFAULT 0,
    next_publish_at     DATETIME(3)       NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    publish_lease_until DATETIME(3)       NULL,
    publish_token       CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NULL,
    sent_at             DATETIME(3)       NULL,
    created_at          DATETIME(3)       NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY IX_outbox_pending (status, next_publish_at),
    KEY IX_outbox_lease (status, publish_lease_until),
    KEY IX_outbox_token (publish_token),
    KEY IX_outbox_attempt (judge_attempt_id, id),
    CONSTRAINT fk_outbox_attempt FOREIGN KEY (judge_attempt_id) REFERENCES judge_attempt (id) ON DELETE RESTRICT,
    CONSTRAINT chk_outbox_status CHECK (status IN ('PENDING', 'PUBLISHING', 'SENT'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS audit_log (
    id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    actor_user_id BIGINT UNSIGNED NULL,
    actor_service VARCHAR(64)     NULL,
    action        VARCHAR(64)     NOT NULL,
    target_type   VARCHAR(32)     NOT NULL,
    target_id     BIGINT UNSIGNED NOT NULL,
    detail_json   JSON            NOT NULL,
    request_id    CHAR(36) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_at    DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY IX_audit_target (target_type, target_id, created_at),
    KEY IX_audit_actor (actor_user_id, created_at),
    CONSTRAINT fk_audit_actor FOREIGN KEY (actor_user_id) REFERENCES app_user (id) ON DELETE RESTRICT,
    CONSTRAINT chk_audit_actor CHECK (actor_user_id IS NOT NULL OR actor_service IS NOT NULL)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS system_guard (
    id          TINYINT UNSIGNED NOT NULL,
    max_pending INT UNSIGNED     NOT NULL DEFAULT 200,
    PRIMARY KEY (id),
    CONSTRAINT chk_guard_id CHECK (id = 1),
    CONSTRAINT chk_guard_max_pending CHECK (max_pending BETWEEN 1 AND 10000)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

INSERT IGNORE INTO system_guard (id, max_pending) VALUES (1, 200);
