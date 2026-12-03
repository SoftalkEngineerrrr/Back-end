package main

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/SoftalkEngineerrrr/Back-end/internal/bootstrap"
	"github.com/SoftalkEngineerrrr/Back-end/internal/identity"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/artifact"
	"github.com/SoftalkEngineerrrr/Back-end/internal/platform/mysql"
	"github.com/SoftalkEngineerrrr/Back-end/internal/problem"
	"github.com/SoftalkEngineerrrr/Back-end/internal/protocol"
)

type seedCase struct {
	Ordinal  uint16
	IsSample bool
	Input    string
	Expected string
}

type seedProblem struct {
	Title       string
	Difficulty  protocol.Difficulty
	Checker     protocol.CheckerType
	StatementMD string
	Cases       []seedCase
}

// main 幂等初始化演示与联调所需的账户、自编题目（含公开样例与隐藏测试点）、试卷与考试（对应 §9.1 第 7 步）。
func main() {
	dsn := os.Getenv("MYSQL_DSN")
	if dsn == "" {
		log.Fatal("MYSQL_DSN is required")
	}
	artDir := os.Getenv("ARTIFACT_DIR")
	if artDir == "" {
		artDir = "./var/artifacts"
	}
	envDigest := os.Getenv("TRUSTED_ENV_DIGEST")
	if envDigest == "" {
		envDigest = bootstrap.DefaultTrustedEnvDigest
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := mysql.NewDB(ctx, mysql.Config{DSN: dsn, MaxOpenConns: 8, MaxIdleConns: 2})
	if err != nil {
		log.Fatalf("connect mysql failed: %v", err)
	}
	defer db.Close()

	store, err := artifact.NewLocalFSStore(artDir)
	if err != nil {
		log.Fatalf("init artifact store failed: %v", err)
	}

	enc := identity.NewBcryptEncoder(10)
	adminID := ensureUser(ctx, db, enc, "admin", "系统管理员", "demo1234", protocol.RoleAdmin)
	teacherID := ensureUser(ctx, db, enc, "teacher", "王老师", "demo1234", protocol.RoleTeacher)
	student1ID := ensureUser(ctx, db, enc, "student", "张同学", "demo1234", protocol.RoleStudent)
	student2ID := ensureUser(ctx, db, enc, "student2", "李同学", "demo1234", protocol.RoleStudent)
	log.Printf("seeded users: admin=%d teacher=%d student=%d student2=%d", adminID, teacherID, student1ID, student2ID)

	problems := []seedProblem{
		{
			Title:      "两数之和（A + B Problem）",
			Difficulty: protocol.DifficultyEasy,
			Checker:    protocol.CheckerTokens,
			StatementMD: `## 题目描述

给定两个整数 $a$ 和 $b$，请计算并输出它们的和 $a + b$。

## 输入格式

一行，包含两个以空格分隔的整数 $a, b$（$-10^{12} \le a, b \le 10^{12}$）。

## 输出格式

一行，输出一个整数表示 $a + b$。

> 提示：请注意 64 位整数范围（C/C++ 请使用 long long）。`,
			Cases: []seedCase{
				{Ordinal: 1, IsSample: true, Input: "1 2\n", Expected: "3\n"},
				{Ordinal: 2, IsSample: true, Input: "-5 12\n", Expected: "7\n"},
				{Ordinal: 3, IsSample: false, Input: "0 0\n", Expected: "0\n"},
				{Ordinal: 4, IsSample: false, Input: "1000000000000 2000000000000\n", Expected: "3000000000000\n"},
				{Ordinal: 5, IsSample: false, Input: "-999999999999 999999999999\n", Expected: "0\n"},
			},
		},
		{
			Title:      "数组升序排序",
			Difficulty: protocol.DifficultyEasy,
			Checker:    protocol.CheckerTokens,
			StatementMD: `## 题目描述

给定长度为 $n$ 的整数数组，请将其按非降序排列并输出。

## 输入格式

第一行包含一个正整数 $n$（$1 \le n \le 10000$）。
第二行包含 $n$ 个空格分隔的整数。

## 输出格式

一行，$n$ 个升序排列后的整数，以单个空格分隔。`,
			Cases: []seedCase{
				{Ordinal: 1, IsSample: true, Input: "5\n5 1 4 2 3\n", Expected: "1 2 3 4 5\n"},
				{Ordinal: 2, IsSample: false, Input: "1\n42\n", Expected: "42\n"},
				{Ordinal: 3, IsSample: false, Input: "6\n-3 0 9 -3 2 1\n", Expected: "-3 -3 0 1 2 9\n"},
			},
		},
		{
			Title:      "最大子段和",
			Difficulty: protocol.DifficultyMedium,
			Checker:    protocol.CheckerTokens,
			StatementMD: `## 题目描述

给定一个包含 $n$ 个整数的序列 $a_1, a_2, \dots, a_n$，求非空连续子数组的最大元素和。

## 输入格式

第一行一个整数 $n$（$1 \le n \le 10^5$）。
第二行 $n$ 个整数 $a_i$（$-10^4 \le a_i \le 10^4$）。

## 输出格式

一行，输出最大连续子段和。`,
			Cases: []seedCase{
				{Ordinal: 1, IsSample: true, Input: "6\n-2 1 -3 4 -1 2\n", Expected: "5\n"},
				{Ordinal: 2, IsSample: false, Input: "4\n-5 -2 -8 -1\n", Expected: "-1\n"},
				{Ordinal: 3, IsSample: false, Input: "5\n1 2 3 4 5\n", Expected: "15\n"},
			},
		},
	}

	var versionIDs []uint64
	for _, sp := range problems {
		pid, vid := ensureProblem(ctx, db, store, teacherID, sp)
		versionIDs = append(versionIDs, vid)
		log.Printf("seeded problem: id=%d versionId=%d title=%s", pid, vid, sp.Title)
	}

	paperID := ensurePaper(ctx, db, teacherID, "2026 秋季算法期中随堂测验卷", []struct {
		VersionID uint64
		Ordinal   uint16
		FullScore string
	}{
		{VersionID: versionIDs[0], Ordinal: 1, FullScore: "40.00"},
		{VersionID: versionIDs[2], Ordinal: 2, FullScore: "60.00"},
	})

	dbNow, err := mysql.NowUTC(ctx, db)
	if err != nil {
		log.Fatalf("query db now failed: %v", err)
	}
	examRunningID := ensureExam(ctx, db, teacherID, paperID, "2026 秋季算法期中随堂测验",
		dbNow.Add(-10*time.Minute), dbNow.Add(2*time.Hour), envDigest, []uint64{student1ID, student2ID})
	examUpcomingID := ensureExam(ctx, db, teacherID, paperID, "期末上机模拟考（未开考演示）",
		dbNow.Add(2*time.Hour), dbNow.Add(4*time.Hour), envDigest, []uint64{student1ID, student2ID})

	log.Printf("seed completed successfully: paper=%d runningExam=%d upcomingExam=%d", paperID, examRunningID, examUpcomingID)
}

func ensureUser(ctx context.Context, db *sqlx.DB, enc identity.PasswordEncoder, username, displayName, password string, role protocol.UserRole) uint64 {
	var existingID uint64
	if err := db.GetContext(ctx, &existingID, `SELECT id FROM app_user WHERE username = ? LIMIT 1`, username); err == nil {
		return existingID
	}
	hash, err := enc.Hash(password)
	if err != nil {
		log.Fatalf("hash password for %s: %v", username, err)
	}
	res, err := db.ExecContext(ctx, `
		INSERT INTO app_user (username, display_name, password_hash, role, status)
		VALUES (?, ?, ?, ?, 'ACTIVE')`, username, displayName, hash, role)
	if err != nil {
		log.Fatalf("insert user %s: %v", username, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		log.Fatalf("read inserted user id for %s: %v", username, err)
	}
	return uint64(id)
}

func ensureProblem(ctx context.Context, db *sqlx.DB, store artifact.Store, ownerID uint64, sp seedProblem) (uint64, uint64) {
	var existing struct {
		ID               uint64  `db:"id"`
		CurrentVersionID *uint64 `db:"current_version_id"`
	}
	if err := db.GetContext(ctx, &existing, `SELECT id, current_version_id FROM problem WHERE title = ? LIMIT 1`, sp.Title); err == nil && existing.CurrentVersionID != nil {
		return existing.ID, *existing.CurrentVersionID
	}

	dbNow, err := mysql.NowUTC(ctx, db)
	if err != nil {
		log.Fatalf("query db time: %v", err)
	}

	var problemID, versionID uint64
	err = mysql.WithTx(ctx, db, func(tx *sqlx.Tx) error {
		pRes, err := tx.ExecContext(ctx, `INSERT INTO problem (title, owner_id, visibility, status) VALUES (?, ?, 'PUBLIC', 'ACTIVE')`, sp.Title, ownerID)
		if err != nil {
			return err
		}
		pid, err := pRes.LastInsertId()
		if err != nil {
			return err
		}
		problemID = uint64(pid)

		v := &problem.ProblemVersion{
			ProblemID:        problemID,
			VersionNo:        1,
			StatementMD:      sp.StatementMD,
			Difficulty:       sp.Difficulty,
			Status:           protocol.VersionReady,
			CheckerType:      sp.Checker,
			TimeLimitMS:      1000,
			WallLimitMS:      3000,
			MemoryLimitKB:    262144,
			OutputLimitBytes: 1048576,
		}
		var cases []problem.TestCase
		for _, c := range sp.Cases {
			inTmp, inBytes, inHash, err := store.PutTemp(ctx, strings.NewReader(c.Input), 1048576)
			if err != nil {
				return err
			}
			inKey, err := store.CommitFromTemp(ctx, inTmp, inHash)
			if err != nil {
				return err
			}
			expTmp, expBytes, expHash, err := store.PutTemp(ctx, strings.NewReader(c.Expected), 1048576)
			if err != nil {
				return err
			}
			expKey, err := store.CommitFromTemp(ctx, expTmp, expHash)
			if err != nil {
				return err
			}
			cases = append(cases, problem.TestCase{
				Ordinal:       c.Ordinal,
				IsSample:      c.IsSample,
				InputKey:      inKey,
				ExpectedKey:   expKey,
				InputHash:     inHash,
				ExpectedHash:  expHash,
				InputBytes:    uint32(inBytes),
				ExpectedBytes: uint32(expBytes),
			})
		}
		contentHash := problem.ComputeContentHash(v, cases)

		vRes, err := tx.ExecContext(ctx, `
			INSERT INTO problem_version
				(problem_id, version_no, statement_md, difficulty, status, revision, checker_type,
				 time_limit_ms, wall_limit_ms, memory_limit_kb, output_limit_bytes, content_hash, ready_at)
			VALUES (?, 1, ?, ?, 'READY', 1, ?, ?, ?, ?, ?, ?, ?)`,
			problemID, v.StatementMD, v.Difficulty, v.CheckerType,
			v.TimeLimitMS, v.WallLimitMS, v.MemoryLimitKB, v.OutputLimitBytes, contentHash, dbNow)
		if err != nil {
			return err
		}
		vid, err := vRes.LastInsertId()
		if err != nil {
			return err
		}
		versionID = uint64(vid)

		for _, tc := range cases {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO test_case (problem_version_id, ordinal, is_sample, input_key, expected_key, input_hash, expected_hash, input_bytes, expected_bytes)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				versionID, tc.Ordinal, tc.IsSample, tc.InputKey, tc.ExpectedKey, tc.InputHash, tc.ExpectedHash, tc.InputBytes, tc.ExpectedBytes); err != nil {
				return err
			}
		}

		_, err = tx.ExecContext(ctx, `UPDATE problem SET current_version_id = ? WHERE id = ?`, versionID, problemID)
		return err
	})
	if err != nil {
		log.Fatalf("seed problem %s: %v", sp.Title, err)
	}
	return problemID, versionID
}

func ensurePaper(ctx context.Context, db *sqlx.DB, ownerID uint64, title string, items []struct {
	VersionID uint64
	Ordinal   uint16
	FullScore string
}) uint64 {
	var id uint64
	if err := db.GetContext(ctx, &id, `SELECT id FROM paper WHERE title = ? LIMIT 1`, title); err == nil {
		return id
	}
	dbNow, err := mysql.NowUTC(ctx, db)
	if err != nil {
		log.Fatalf("query db time for paper %s: %v", title, err)
	}
	err = mysql.WithTx(ctx, db, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO paper (owner_id, title, status, revision, sealed_at) VALUES (?, ?, 'SEALED', 1, ?)`, ownerID, title, dbNow)
		if err != nil {
			return err
		}
		pid, err := res.LastInsertId()
		if err != nil {
			return err
		}
		id = uint64(pid)
		for _, it := range items {
			if _, err := tx.ExecContext(ctx, `INSERT INTO paper_item (paper_id, problem_version_id, ordinal, full_score) VALUES (?, ?, ?, ?)`,
				id, it.VersionID, it.Ordinal, it.FullScore); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Fatalf("seed paper %s: %v", title, err)
	}
	return id
}

func ensureExam(ctx context.Context, db *sqlx.DB, ownerID, paperID uint64, title string, startAt, endAt time.Time, envDigest string, memberIDs []uint64) uint64 {
	var id uint64
	if err := db.GetContext(ctx, &id, `SELECT id FROM exam WHERE title = ? LIMIT 1`, title); err == nil {
		return id
	}
	err := mysql.WithTx(ctx, db, func(tx *sqlx.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO exam (owner_id, paper_id, title, state, start_at, end_at, environment_digest, allowed_languages, feedback_policy)
			VALUES (?, ?, ?, 'SCHEDULED', ?, ?, ?, ?, 'VERDICT_ONLY')`,
			ownerID, paperID, title, startAt.UTC(), endAt.UTC(), envDigest, protocol.DefaultAllowedLanguagesJSON())
		if err != nil {
			return err
		}
		eid, err := res.LastInsertId()
		if err != nil {
			return err
		}
		id = uint64(eid)
		for _, uid := range memberIDs {
			if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO exam_member (exam_id, user_id) VALUES (?, ?)`, id, uid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Fatalf("seed exam %s: %v", title, err)
	}
	return id
}
