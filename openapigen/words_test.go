package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

// storing is a service that writes and reads a table's state, as sqlc makes it.
const storing = `package main

import (
	"context"

	"example.test/service/internal/apigen"
	"GOLIB/apicall"
)

type row interface{ Scan(...any) error }

type db interface {
	Exec(context.Context, string, ...any) (any, error)
	QueryRow(context.Context, string, ...any) row
}

const setState = "-- name: SetState :exec\nupdate job set state = $2 where id = $1"

type setStateParams struct{ ID, State string }

func set(ctx context.Context, d db, p setStateParams) error {
	_, err := d.Exec(ctx, setState, p.ID, p.State)
	return err
}

const getJob = "-- name: GetJob :one\nselect j.id, j.state\nfrom job j where j.id = $1"

type job struct{ ID, State string }

func get(ctx context.Context, d db, id string) (job, error) {
	r := d.QueryRow(ctx, getJob, id)
	var j job
	err := r.Scan(&j.ID, &j.State)
	return j, err
}

const phase = "ACTIVE"

func stateOf(done bool) string {
	switch {
	case done:
		return "TIMED_OUT"
	}
	return phase
}

func run(ctx context.Context, d db) (apigen.State, error) {
	if err := set(ctx, d, setStateParams{ID: "SOME_ID", State: stateOf(true)}); err != nil {
		return apigen.State{}, err
	}
	j, err := get(ctx, d, "1")
	return apicall.Stored(apigen.ParseState, j.State), err
}
`

func TestAWordTheEnumLacksIsFound(t *testing.T) {
	const table = "create table job (id text primary key, state text not null);\n"
	const bound = "create table job (id text primary key, state text not null check (state in ('ACTIVE', 'TIMED_OUT')));\n"
	in := func(old, now string) string {
		if !strings.Contains(storing, old) {
			t.Fatalf("no %q", old)
		}
		return strings.Replace(storing, old, now, 1)
	}
	for _, c := range []struct {
		name, code, sql, exceptions string
		want                        string
	}{
		{"words the enum has", storing, table, "", ""},
		{"a constant", in(`phase = "ACTIVE"`, `phase = "AUTOMATION"`), table, "", `more.go:37 writes it into job.state`},
		{"a literal that is returned", in(`"TIMED_OUT"`, `"GONE"`), table, "", `more.go:42 writes it into job.state`},
		{"a word in a query", in("set state = $2", "set state = case when $2 = 'x' then 'GONE' else $2 end"), table, "", `answers "GONE" as State`},
		{"a word a query only compares", in("where id = $1\"", "where id = $1 and state <> 'GONE'\""), table, "", ""},
		{"a word the reading query leaves out", in("where j.id = $1", "where j.id = $1 and j.state not in ('GONE')"), table + "insert into job values ('1', 'GONE');\n", "", ""},
		{"a word a migration writes", storing, table + "update job set state = 'GONE' where id = '1';\n", "", "migrations/V0001__job.sql:2 writes it"},
		{"a default", storing, strings.Replace(table, "not null", "not null default 'NEW'", 1), "", `answers "NEW" as State`},
		{"a word copied from another column", storing, table + "create table old (s text check (s in ('ACTIVE', 'GONE')));\ninsert into job (id, state) select 'x', o.s from old o;\n", "", `answers "GONE" as State`},
		{"a word a CHECK allows", storing, strings.Replace(bound, "'TIMED_OUT'", "'TIMED_OUT', 'GONE'", 1), "", "a CHECK in the migrations writes it"},
		{"a CHECK that was replaced", storing, strings.Replace(bound, "'TIMED_OUT'", "'TIMED_OUT', 'GONE'", 1) + "alter table job drop constraint job_state_check;\nalter table job add constraint state_words check (state in ('ACTIVE', 'TIMED_OUT'));\n", "", ""},
		{"a column that was renamed", storing, strings.Replace(table, "state", "status", 1) + "update job set status = 'GONE';\nalter table job rename column status to state;\n", "", `answers "GONE" as State`},
		{"an excepted word", in(`phase = "ACTIVE"`, `phase = "AUTOMATION"`), table, "words:\n  - { enum: State, word: AUTOMATION, reason: never read }\n", ""},
		{"an exception without a reason", storing, table, "words:\n  - { enum: State, word: AUTOMATION }\n", "a word needs its enum and a reason"},
		{"an exception nothing needs", storing, table, "words:\n  - { enum: State, word: AUTOMATION, reason: never read }\n", "excepts the word AUTOMATION of State, which nothing writes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]string{"more.go": strings.ReplaceAll(c.code, "GOLIB", golib), "migrations/V0001__job.sql": c.sql}
			if c.exceptions != "" {
				files[exceptionsFile] = c.exceptions
			}
			err := check(repository(t, files), "")
			switch {
			case c.want == "" && err != nil:
				t.Error(err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestWordsSaysWhereItLosesTheTrail(t *testing.T) {
	root := repository(t, map[string]string{
		"migrations/V0001__job.sql": "create table job (id text primary key, state text not null);\n",
		"more.go":                   strings.ReplaceAll(storing, "GOLIB", golib),
		"outside.go":                "package main\n\nimport (\n\t\"os\"\n\n\t\"example.test/service/internal/apigen\"\n)\n\nfunc configured() (apigen.State, error) { return apigen.ParseState(os.Getenv(\"STATE\")) }\n",
	})
	var out bytes.Buffer
	if err := listWords(root, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"more.go:52 State: every word written today is known; no CHECK bounds job.state\n",
		"outside.go:9 State: not followed at outside.go:9\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}

func TestWhatAQueryAnswers(t *testing.T) {
	d := &schema{tables: map[string][]string{}, checks: map[string]map[string][]lexeme{}}
	d.migrate("create table a (id text, state text); create table b (id text, a_id text, state text, constraint c check (state is null or state in ('X', 'it''s')));", "m")
	if got, _ := d.allowed(column{"b", "state"}); !reflect.DeepEqual(got, []string{"X", "it's"}) {
		t.Errorf("the CHECK leaves %q", got)
	}
	if _, ok := d.allowed(column{"a", "state"}); ok {
		t.Error("a column without a CHECK is bound")
	}
	for query, want := range map[string]string{
		"select a.*, b.state from a join b on b.a_id = a.id":                                                   "a.id|a.state|b.state",
		"select x.state::text as s from (select id, state from a) x":                                           "a.state",
		"with n as (update a set state = 'X' returning id, state) select n.state, n.id from n":                 "a.state|a.id",
		"select coalesce(b.state, 'NONE'), (select a.state from a where a.id = b.a_id) from b":                 "b.state,'NONE'|a.state",
		"select case when b.state = 'X' then 'Y' when true then $1 else a.state end from a, b":                 "'Y',$1,a.state",
		"select state from a union all select 'Z'":                                                             "a.state,'Z'",
		"select lower(state), count(*) from a":                                                                 "?|?",
		"insert into a (id, state) values ($1, $2) on conflict (id) do update set state = 'X' returning state": "a.state",
		"select distinct on (a.id) a.id, a.state from a order by a.id":                                         "a.id|a.state",
	} {
		var outs []string
		for _, o := range d.statement(tokens(query), nil, nil) {
			var vs []string
			for _, v := range o.values {
				switch {
				case v.open:
					vs = append(vs, "?")
				case v.param > 0:
					vs = append(vs, "$1")
				case v.word != "":
					vs = append(vs, "'"+v.word+"'")
				default:
					vs = append(vs, v.col.String())
				}
			}
			outs = append(outs, strings.Join(vs, ","))
		}
		if got := strings.Join(outs, "|"); got != want {
			t.Errorf("%s\n got %s\nwant %s", query, got, want)
		}
	}
}
