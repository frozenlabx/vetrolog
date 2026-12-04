package types

import "testing"

func TestClassifyStatement(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want StatementKind
		verb string
	}{
		// Reads
		{"select", "SELECT * FROM users", StmtRead, "SELECT"},
		{"select trailing semicolon", "select 1;", StmtRead, "SELECT"},
		{"select trailing comment", "SELECT 1; -- done", StmtRead, "SELECT"},
		{"leading line comment", "-- note\nSELECT 1", StmtRead, "SELECT"},
		{"leading block comment", "/* hi */ SELECT 1", StmtRead, "SELECT"},
		{"parenthesised", "(SELECT 1) UNION (SELECT 2)", StmtRead, "SELECT"},
		{"cte read", "WITH x AS (SELECT 1) SELECT * FROM x", StmtRead, "WITH"},
		{"show", "SHOW TABLES", StmtRead, "SHOW"},
		{"explain", "EXPLAIN SELECT 1", StmtRead, "EXPLAIN"},
		{"pragma read", "PRAGMA table_info(users)", StmtRead, "PRAGMA"},
		{"semicolon in string", "SELECT ';DROP TABLE t'", StmtRead, "SELECT"},
		{"semicolon in identifier", `SELECT "a;b", ` + "`c;d`" + `, [e;f] FROM t`, StmtRead, "SELECT"},
		{"doubled quote", "SELECT 'it''s; fine'", StmtRead, "SELECT"},
		{"dollar quote", "SELECT $$ ; DROP TABLE t; $$", StmtRead, "SELECT"},
		{"tagged dollar quote", "SELECT $fn$ ; $fn$", StmtRead, "SELECT"},
		{"positional param", "SELECT * FROM t WHERE id = $1", StmtRead, "SELECT"},
		{"unicode", "SELECT 'héllo ✓' /* ünï */ FROM t", StmtRead, "SELECT"},

		// DML
		{"insert", "INSERT INTO t VALUES (1)", StmtDML, "INSERT"},
		{"update", "update t set a = 1 where id = 2", StmtDML, "UPDATE"},
		{"delete", "DELETE FROM t", StmtDML, "DELETE"},
		{"replace", "REPLACE INTO t VALUES (1)", StmtDML, "REPLACE"},
		{"merge", "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE", StmtDML, "MERGE"},
		{"cte delete", "WITH gone AS (DELETE FROM t RETURNING *) SELECT * FROM gone", StmtDML, "WITH"},

		// DDL
		{"drop", "DROP TABLE users", StmtDDL, "DROP"},
		{"alter", "ALTER TABLE t ADD c INT", StmtDDL, "ALTER"},
		{"create", "CREATE TABLE t (id INT)", StmtDDL, "CREATE"},
		{"truncate", "TRUNCATE users", StmtDDL, "TRUNCATE"},
		{"select into", "SELECT * INTO backup FROM users", StmtDDL, "SELECT"},
		{"create function body", "CREATE FUNCTION f() RETURNS int AS $$ SELECT 1; $$ LANGUAGE sql", StmtDDL, "CREATE"},

		// Unknown: never safe to simulate
		{"empty", "   ", StmtUnknown, ""},
		{"comment only", "-- nothing", StmtUnknown, ""},
		{"two statements", "SELECT 1; DROP TABLE t", StmtUnknown, ""},
		{"dml then commit", "DELETE FROM t; COMMIT", StmtUnknown, ""},
		{"commit", "COMMIT", StmtUnknown, "COMMIT"},
		{"exec", "EXEC sp_who", StmtUnknown, "EXEC"},
		{"call", "CALL cleanup()", StmtUnknown, "CALL"},
		{"grant", "GRANT ALL ON t TO bob", StmtUnknown, "GRANT"},
		{"explain analyze", "EXPLAIN ANALYZE DELETE FROM t", StmtUnknown, "EXPLAIN"},
		{"explain analyze pg options", "EXPLAIN (ANALYZE, BUFFERS) DELETE FROM t", StmtUnknown, "EXPLAIN"},
		{"analyze", "ANALYZE SELECT 1", StmtUnknown, "ANALYZE"},
		{"pragma write", "PRAGMA journal_mode = WAL", StmtUnknown, "PRAGMA"},
		{"unterminated string", "SELECT 'oops", StmtUnknown, ""},
		{"unterminated comment", "SELECT 1 /* oops", StmtUnknown, ""},
		// Backslash ambiguity: MySQL reads 'a\'' as one string, standard SQL as
		// 'a\' followed by more SQL. Both lexings must agree or we refuse.
		{"backslash hides statement", `SELECT 'a\'; DROP TABLE t; -- '`, StmtUnknown, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyStatement(tt.sql)
			if got.Kind != tt.want {
				t.Errorf("ClassifyStatement(%q).Kind = %v, want %v", tt.sql, got.Kind, tt.want)
			}
			if got.Verb != tt.verb {
				t.Errorf("ClassifyStatement(%q).Verb = %q, want %q", tt.sql, got.Verb, tt.verb)
			}
		})
	}
}

func TestClassifyStatementBody(t *testing.T) {
	got := ClassifyStatement("-- why\n  UPDATE t SET a = 1 WHERE id = 2 ;  ")
	if got.Body != "UPDATE t SET a = 1 WHERE id = 2" {
		t.Errorf("Body = %q", got.Body)
	}
}

func TestExplainable(t *testing.T) {
	cases := map[string]bool{
		"SELECT 1":                 true,
		"DELETE FROM t":            true,
		"DROP TABLE t":             false,
		"ANALYZE SELECT 1":         false,
		"SELECT 1; DROP TABLE t":   false,
		"EXPLAIN ANALYZE SELECT 1": false,
	}
	for sql, want := range cases {
		if got := ClassifyStatement(sql).Explainable(); got != want {
			t.Errorf("Explainable(%q) = %v, want %v", sql, got, want)
		}
	}
}
