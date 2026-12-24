package main

import (
	"slices"
	"strconv"
	"strings"
)

// A small reader of the SQL a service has as text: which words and which other
// columns a statement writes into a column or answers in one, and which words a
// CHECK leaves to a column. It is no parser of all of PostgreSQL: of what it does
// not know it says nothing.

type lexeme struct {
	text   string // lower case, but for a word in quotes
	word   bool   // 'a word in quotes'
	line   int    // from the start of the text, 0 first
	quoted bool   // "a name in quotes"
}

func (t lexeme) is(s string) bool { return !t.word && !t.quoted && t.text == s }

func tokens(sql string) (out []lexeme) {
	line := 0
	name := func(c byte) bool {
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
	}
	for i := 0; i < len(sql); {
		c, start, at := sql[i], i, line
		switch {
		case c == '\n':
			line++
			i++
		case c == ' ' || c == '\t' || c == '\r':
			i++
		case strings.HasPrefix(sql[i:], "--"):
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case strings.HasPrefix(sql[i:], "/*"):
			end := strings.Index(sql[i:], "*/")
			if end < 0 {
				return out
			}
			line += strings.Count(sql[i:i+end], "\n")
			i += end + 2
		case c == '\'' || c == '"':
			var b strings.Builder
			for i++; i < len(sql); i++ {
				if sql[i] == c {
					if i+1 == len(sql) || sql[i+1] != c {
						break
					}
					i++
				}
				if sql[i] == '\n' {
					line++
				}
				b.WriteByte(sql[i])
			}
			i++
			out = append(out, lexeme{text: b.String(), word: c == '\'', quoted: c == '"', line: at})
		case c == '$' && i+1 < len(sql) && sql[i+1] >= '0' && sql[i+1] <= '9':
			for i++; i < len(sql) && sql[i] >= '0' && sql[i] <= '9'; i++ {
			}
			out = append(out, lexeme{text: sql[start:i], line: at})
		case c == '$':
			// $$ a function's body $$
			tag := strings.IndexByte(sql[i+1:], '$')
			if tag < 0 {
				return out
			}
			delimiter := sql[i : i+tag+2]
			end := strings.Index(sql[i+len(delimiter):], delimiter)
			if end < 0 {
				return out
			}
			i += 2*len(delimiter) + end
			line += strings.Count(sql[start:i], "\n")
			out = append(out, lexeme{text: "$$", line: at})
		case name(c):
			for i < len(sql) && name(sql[i]) {
				i++
			}
			out = append(out, lexeme{text: strings.ToLower(sql[start:i]), line: at})
		default:
			i++
			if strings.HasPrefix(sql[start:], "::") || strings.HasPrefix(sql[start:], "||") || strings.HasPrefix(sql[start:], "<>") || strings.HasPrefix(sql[start:], "!=") {
				i++
			}
			out = append(out, lexeme{text: sql[start:i], line: at})
		}
	}
	return out
}

// split cuts ts at each top level token that is sep.
func split(ts []lexeme, sep string) (out [][]lexeme) {
	depth, from := 0, 0
	for i, t := range ts {
		switch {
		case t.is("(") || t.is("[") || t.is("case"):
			depth++
		case t.is(")") || t.is("]") || t.is("end"):
			depth--
		case depth == 0 && t.is(sep):
			out = append(out, ts[from:i])
			from = i + 1
		}
	}
	return append(out, ts[from:])
}

// find is the place of the first top level token that is one of words, or len(ts).
func find(ts []lexeme, words ...string) int {
	depth := 0
	for i, t := range ts {
		switch {
		case t.is("(") || t.is("[") || t.is("case"):
			depth++
		case t.is(")") || t.is("]") || t.is("end"):
			depth--
		case depth == 0 && !t.word && !t.quoted && slices.Contains(words, t.text):
			return i
		}
	}
	return len(ts)
}

// closing is the place of the bracket that closes the one at ts[0].
func closing(ts []lexeme) int {
	depth := 0
	for i, t := range ts {
		if t.is("(") {
			depth++
		} else if t.is(")") {
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(ts) - 1
}

func bare(ts []lexeme) []lexeme {
	for len(ts) > 1 && ts[0].is("(") && closing(ts) == len(ts)-1 {
		ts = ts[1 : len(ts)-1]
	}
	return ts
}

func starts(ts []lexeme, words ...string) bool {
	if len(ts) < len(words) {
		return false
	}
	for i, w := range words {
		if !ts[i].is(w) {
			return false
		}
	}
	return true
}

// column is one of a table.
type column struct{ table, name string }

func (c column) String() string { return c.table + "." + c.name }

// datum is what an expression can be: a word, a column's value or a parameter.
type datum struct {
	word  string
	line  int
	col   column
	param int
	open  bool   // something this reader does not follow
	rules []rule // what the query's WHERE leaves of the column
}

// rule is a condition a word meets: it is one of words, or is none of them.
type rule struct {
	words []string
	not   bool
}

func (d datum) can(word string) bool {
	for _, r := range d.rules {
		if slices.Contains(r.words, word) == r.not {
			return false
		}
	}
	return true
}

// schema is the tables as the migrations leave them.
type schema struct {
	tables map[string][]string
	checks map[string]map[string][]lexeme // of a table, by the constraint's name
	writes []sqlWrite
}

type sqlWrite struct {
	col    column
	values []datum
	at     string // of a migration
}

// output is a column of a query's answer.
type output struct {
	name   string
	values []datum
}

// relation is what a name in a FROM stands for: a table, or a query's answer.
type relation struct {
	table string
	outs  []output
}

type scope struct {
	names []string
	rels  map[string]relation
	outer *scope
	ctes  map[string][]output
	rules map[string][]rule // of a relation's column, "s.state"
}

func (s *scope) ruled(vs []datum, relation, name string) []datum {
	rules := s.rules[relation+"."+name]
	if len(rules) == 0 {
		return vs
	}
	vs = slices.Clone(vs)
	for i := range vs {
		vs[i].rules = slices.Concat(vs[i].rules, rules)
	}
	return vs
}

// where reads what the WHERE in ts demands of a column in any case:
// "s.state in ('A', 'B')", "not in", "=" and "<>", joined by AND.
func (d *schema) where(ts []lexeme, s *scope) {
	i := find(ts, "where")
	if i == len(ts) {
		return
	}
	ts = ts[i+1:]
	ts = ts[:find(ts, "group", "order", "having", "limit", "offset", "for", "window", "returning")]
	for _, must := range split(ts, "and") {
		must = bare(must)
		n, relation := 1, ""
		if len(must) > 3 && must[1].is(".") {
			n, relation = 3, must[0].text
		}
		if len(must) < n+2 {
			continue
		}
		called, rest := must[n-1].text, must[n:]
		if relation == "" {
			for _, r := range s.names {
				if _, ok := d.of(s.rels[r], called); ok {
					relation = r
					break
				}
			}
		}
		r := rule{}
		switch {
		case starts(rest, "not", "in"):
			r.not, rest = true, rest[1:]
		case starts(rest, "<>") || starts(rest, "!="):
			r.not, rest = true, append([]lexeme{{text: "="}}, rest[1:]...)
		}
		if words, ok := oneOf(append([]lexeme{{text: called}}, rest...), called); ok {
			r.words = words
			if s.rules == nil {
				s.rules = map[string][]rule{}
			}
			s.rules[relation+"."+called] = append(s.rules[relation+"."+called], r)
		}
	}
}

func (s *scope) cte(name string) ([]output, bool) {
	for ; s != nil; s = s.outer {
		if o, ok := s.ctes[name]; ok {
			return o, true
		}
	}
	return nil, false
}

func (d *schema) of(r relation, name string) ([]datum, bool) {
	if r.table != "" {
		if slices.Contains(d.tables[r.table], name) {
			return []datum{{col: column{r.table, name}}}, true
		}
		return nil, false
	}
	for _, o := range r.outs {
		if o.name == name {
			return o.values, true
		}
	}
	return nil, false
}

func (d *schema) lookup(s *scope, qualifier, name string) (out []datum) {
	for ; s != nil; s = s.outer {
		if qualifier != "" {
			if r, ok := s.rels[qualifier]; ok {
				v, _ := d.of(r, name)
				return s.ruled(v, qualifier, name)
			}
			continue
		}
		found := false
		for _, n := range s.names {
			if v, ok := d.of(s.rels[n], name); ok {
				out, found = append(out, s.ruled(v, n, name)...), true
			}
		}
		if found {
			return out
		}
	}
	return nil
}

// values are what the expression ts can be, as far as it is told: what CASE and
// COALESCE choose between, not what they compare.
func (d *schema) values(ts []lexeme, s *scope) []datum {
	ts = bare(ts)
	switch {
	case len(ts) == 1 && (ts[0].is("null") || ts[0].is("default")), len(ts) == 3 && ts[0].is("excluded"):
		return nil // no word, or one the statement names elsewhere
	}
	if out := d.follow(ts, s); len(out) > 0 {
		return out
	}
	return []datum{{open: true}}
}

func (d *schema) follow(ts []lexeme, s *scope) (out []datum) {
	if i := find(ts, "::"); i < len(ts) {
		return d.values(ts[:i], s)
	}
	switch {
	case len(ts) == 0:
		return nil
	case starts(ts, "select") || starts(ts, "with"):
		if outs := d.statement(ts, s, nil); len(outs) > 0 {
			return outs[0].values
		}
	case starts(ts, "case"):
		depth := 0
		for i, t := range ts {
			switch {
			case t.is("case") || t.is("("):
				depth++
			case t.is("end") || t.is(")"):
				depth--
			case depth == 1 && (t.is("then") || t.is("else")):
				rest := ts[i+1:]
				out = append(out, d.values(rest[:min(find(rest, "when", "else"), caseEnd(rest))], s)...)
			}
		}
	case len(ts) > 2 && ts[1].is("(") && closing(ts[1:]) == len(ts)-2:
		args := split(ts[2:len(ts)-1], ",")
		switch ts[0].text {
		case "coalesce", "greatest", "least":
			for _, a := range args {
				out = append(out, d.values(a, s)...)
			}
		case "nullif", "max", "min":
			return d.values(args[0], s)
		case "cast":
			return d.values(args[0][:find(args[0], "as")], s)
		}
	case len(ts) == 1 && ts[0].word:
		return []datum{{word: ts[0].text, line: ts[0].line}}
	case len(ts) == 1 && strings.HasPrefix(ts[0].text, "$") && !ts[0].quoted:
		if n, err := strconv.Atoi(ts[0].text[1:]); err == nil {
			return []datum{{param: n}}
		}
	case len(ts) == 1:
		return d.lookup(s, "", ts[0].text)
	case len(ts) == 3 && ts[1].is("."):
		return d.lookup(s, ts[0].text, ts[2].text)
	}
	return out
}

func caseEnd(ts []lexeme) int {
	depth := 0
	for i, t := range ts {
		if t.is("case") {
			depth++
		} else if t.is("end") {
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return len(ts)
}

// name reads a table's name at the start of ts, without its schema, and how
// many tokens it takes.
func name(ts []lexeme) (string, int) {
	if len(ts) >= 3 && ts[1].is(".") {
		return ts[2].text, 3
	}
	if len(ts) == 0 {
		return "", 0
	}
	return ts[0].text, 1
}

var afterFrom = []string{"where", "group", "order", "having", "limit", "offset", "for", "window", "returning", "union", "except", "intersect", "on", "using", "join", "left", "right", "inner", "full", "cross", "set", "values", "select", "default", "tablesample"}

// from adds what the FROM clause ts names to s.
func (d *schema) from(ts []lexeme, s *scope) {
	item := true
	for i := 0; i < len(ts); i++ {
		t := ts[i]
		switch {
		case t.is(",") || t.is("join"):
			item = true
			continue
		case t.is("lateral") || t.is("only"):
			continue
		case !item:
			if t.is("(") {
				i += closing(ts[i:])
			}
			continue
		}
		item = false
		var r relation
		var called string
		n := 1
		if t.is("(") {
			end := closing(ts[i:])
			r.outs = d.statement(ts[i+1:i+end], s, nil)
			n = end + 1
		} else {
			called, n = name(ts[i:])
			if outs, ok := s.cte(called); ok {
				r.outs = outs
			} else {
				r.table = called
			}
		}
		i += n - 1
		if i+1 < len(ts) && ts[i+1].is("as") {
			i++
		}
		if i+1 < len(ts) && !ts[i+1].is(",") && !ts[i+1].is("(") && !slices.Contains(afterFrom, ts[i+1].text) {
			i++
			called = ts[i].text
		}
		s.names = append(s.names, called)
		s.rels[called] = r
	}
}

// outputs are the columns the select list ts answers.
func (d *schema) outputs(ts []lexeme, s *scope) (out []output) {
	for _, e := range split(ts, ",") {
		if len(e) == 0 {
			continue
		}
		if last := e[len(e)-1]; last.is("*") && (len(e) == 1 || len(e) == 3 && e[1].is(".")) {
			for _, n := range s.names {
				if len(e) == 3 && e[0].text != n {
					continue
				}
				r := s.rels[n]
				out = append(out, r.outs...)
				for _, c := range d.tables[r.table] {
					out = append(out, output{c, []datum{{col: column{r.table, c}}}})
				}
			}
			continue
		}
		called := e[len(e)-1].text
		if as := find(e, "as"); as < len(e) {
			e = e[:as]
		} else if n := len(e); n > 1 && !e[n-1].word && !e[n-2].is(".") && !e[n-2].is("::") && (e[n-2].is(")") || e[n-2].is("end") || n == 2 || e[n-2].word) && !e[n-1].is(")") && !e[n-1].is("end") {
			e = e[:n-1]
		}
		out = append(out, output{called, d.values(e, s)})
	}
	return out
}

// statement reads a query. write gets each value it writes into a column.
func (d *schema) statement(ts []lexeme, outer *scope, write func(column, []datum)) []output {
	ts = bare(ts)
	if write == nil {
		write = func(column, []datum) {}
	}
	s := &scope{rels: map[string]relation{}, outer: outer, ctes: map[string][]output{}}
	if starts(ts, "with") {
		ts = ts[1:]
		if starts(ts, "recursive") {
			ts = ts[1:]
		}
		for len(ts) > 0 {
			called := ts[0].text
			ts = ts[1:]
			var names []lexeme
			if starts(ts, "(") {
				end := closing(ts)
				names, ts = ts[1:end], ts[end+1:]
			}
			open := find(ts, "insert", "update", "delete", "select")
			for i, t := range ts {
				if t.is("(") {
					open = i
					break
				}
			}
			if open >= len(ts) {
				return nil
			}
			end := open + closing(ts[open:])
			outs := d.statement(ts[open+1:end], s, write)
			for i, n := range split(names, ",") {
				if i < len(outs) && len(n) == 1 {
					outs[i].name = n[0].text
				}
			}
			s.ctes[called] = outs
			ts = ts[end+1:]
			if !starts(ts, ",") {
				break
			}
			ts = ts[1:]
		}
	}
	returning := func(ts []lexeme) []output {
		if i := find(ts, "returning"); i < len(ts) {
			return d.outputs(ts[i+1:], s)
		}
		return nil
	}
	switch {
	case starts(ts, "select"):
		if i := find(ts, "union", "except", "intersect"); i < len(ts) {
			rest := ts[i+1:]
			if starts(rest, "all") {
				rest = rest[1:]
			}
			outs, more := d.statement(ts[:i], s, write), d.statement(rest, s, write)
			for j := range min(len(outs), len(more)) {
				outs[j].values = slices.Concat(outs[j].values, more[j].values)
			}
			return outs
		}
		ts = ts[1:]
		if starts(ts, "distinct") {
			ts = ts[1:]
			if starts(ts, "on", "(") {
				ts = ts[closing(ts[1:])+2:]
			}
		}
		list := find(ts, "from", "where", "group", "order", "limit", "having")
		if list < len(ts) && ts[list].is("from") {
			rest := ts[list+1:]
			d.from(rest[:find(rest, "where", "group", "order", "having", "limit", "offset", "for", "window")], s)
			d.where(rest, s)
		}
		return d.outputs(ts[:list], s)
	case starts(ts, "values"):
		var outs []output
		for _, row := range split(ts[1:], ",") {
			for i, e := range split(bare(row), ",") {
				if i == len(outs) {
					outs = append(outs, output{name: "column" + strconv.Itoa(i+1)})
				}
				outs[i].values = append(outs[i].values, d.values(e, s)...)
			}
		}
		return outs
	case starts(ts, "insert", "into"):
		ts = ts[2:]
		table, n := name(ts)
		called := table
		ts = ts[n:]
		if starts(ts, "as") {
			called, ts = ts[1].text, ts[2:]
		}
		s.names, s.rels[called] = append(s.names, called), relation{table: table}
		columns := d.tables[table]
		if starts(ts, "(") {
			columns = nil
			end := closing(ts)
			for _, c := range split(ts[1:end], ",") {
				if len(c) > 0 {
					columns = append(columns, c[0].text)
				}
			}
			ts = ts[end+1:]
		}
		source := ts[:find(ts, "on", "returning")]
		// ON of a join in the select's FROM is no ON CONFLICT.
		for i := range ts {
			if starts(ts[i:], "on", "conflict") {
				source = ts[:i]
				break
			} else if ts[i].is("returning") || i == len(ts)-1 {
				source = ts[:i]
				if !ts[i].is("returning") {
					source = ts
				}
				break
			}
		}
		for i, o := range d.statement(source, &scope{outer: outer, ctes: s.ctes, rels: map[string]relation{}}, write) {
			if i < len(columns) {
				write(column{table, columns[i]}, o.values)
			}
		}
		rest := ts[len(source):]
		if i := find(rest, "set"); i < len(rest) {
			d.set(rest[i+1:], table, s, write)
		}
		return returning(rest)
	case starts(ts, "update"):
		ts = ts[1:]
		if starts(ts, "only") {
			ts = ts[1:]
		}
		i := find(ts, "set")
		if i == len(ts) {
			return nil
		}
		table, _ := name(ts)
		d.from(ts[:i], s)
		rest := ts[i+1:]
		if f := find(rest, "from"); f < len(rest) {
			from := rest[f+1:]
			d.from(from[:find(from, "where", "returning")], s)
		}
		d.set(rest, table, s, write)
		return returning(rest)
	case starts(ts, "delete", "from"):
		rest := ts[2:]
		d.from(rest[:find(rest, "where", "returning", "using")], s)
		return returning(rest)
	}
	return nil
}

// set reads the assignments of an UPDATE.
func (d *schema) set(ts []lexeme, table string, s *scope, write func(column, []datum)) {
	for _, a := range split(ts[:find(ts, "from", "where", "returning")], ",") {
		eq := find(a, "=")
		if eq == len(a) || eq == 0 {
			continue
		}
		to, is := split(bare(a[:eq]), ","), a[eq+1:]
		if len(to) == 1 {
			write(column{table, to[0][0].text}, d.values(is, s))
			continue
		}
		if starts(is, "row") {
			is = is[1:]
		}
		if inner := bare(is); starts(inner, "select") {
			for i, o := range d.statement(inner, s, write) {
				if i < len(to) {
					write(column{table, to[i][0].text}, o.values)
				}
			}
			continue
		}
		for i, e := range split(bare(is), ",") {
			if i < len(to) {
				write(column{table, to[i][0].text}, d.values(e, s))
			}
		}
	}
}

// migrate applies the statements of a migration, in order.
func (d *schema) migrate(sql, file string) {
	for _, ts := range split(tokens(sql), ";") {
		switch {
		case starts(ts, "create", "table"):
			ts = ts[2:]
			if starts(ts, "if", "not", "exists") {
				ts = ts[3:]
			}
			table, n := name(ts)
			if ts = ts[n:]; !starts(ts, "(") {
				continue
			}
			d.tables[table], d.checks[table] = nil, map[string][]lexeme{}
			for _, e := range split(ts[1:closing(ts)], ",") {
				d.define(table, e, file)
			}
		case starts(ts, "drop", "table"):
			for _, t := range split(ts[2:], ",") {
				if starts(t, "if", "exists") {
					t = t[2:]
				}
				n, _ := name(t)
				delete(d.tables, n)
				delete(d.checks, n)
			}
		case starts(ts, "alter", "table"):
			ts = ts[2:]
			for starts(ts, "if") || starts(ts, "exists") || starts(ts, "only") {
				ts = ts[1:]
			}
			table, n := name(ts)
			for _, a := range split(ts[n:], ",") {
				table = d.alter(table, a, file)
			}
		default:
			d.statement(ts, nil, func(c column, v []datum) { d.writes = append(d.writes, sqlWrite{c, v, file}) })
		}
	}
}

func (d *schema) alter(table string, ts []lexeme, file string) string {
	drop := func(ts []lexeme) string {
		if starts(ts, "if", "exists") {
			ts = ts[2:]
		}
		return ts[0].text
	}
	switch {
	case starts(ts, "add"):
		if ts = ts[1:]; starts(ts, "column") {
			ts = ts[1:]
		}
		if starts(ts, "if", "not", "exists") {
			ts = ts[3:]
		}
		d.define(table, ts, file)
	case starts(ts, "drop", "constraint"):
		delete(d.checks[table], drop(ts[2:]))
	case starts(ts, "drop"):
		if ts = ts[1:]; starts(ts, "column") {
			ts = ts[1:]
		}
		gone := drop(ts)
		d.tables[table] = slices.DeleteFunc(d.tables[table], func(c string) bool { return c == gone })
		for n, check := range d.checks[table] {
			if slices.ContainsFunc(check, func(t lexeme) bool { return !t.word && t.text == gone }) {
				delete(d.checks[table], n)
			}
		}
	case starts(ts, "rename", "constraint") && len(ts) == 5:
		d.checks[table][ts[4].text] = d.checks[table][ts[2].text]
		delete(d.checks[table], ts[2].text)
	case starts(ts, "rename", "to"):
		to := ts[2].text
		d.tables[to], d.checks[to] = d.tables[table], d.checks[table]
		delete(d.tables, table)
		delete(d.checks, table)
		d.rename(func(c column) column {
			if c.table == table {
				c.table = to
			}
			return c
		})
		return to
	case starts(ts, "rename"):
		if ts = ts[1:]; starts(ts, "column") {
			ts = ts[1:]
		}
		if len(ts) != 3 {
			return table
		}
		from, to := ts[0].text, ts[2].text
		for i, c := range d.tables[table] {
			if c == from {
				d.tables[table][i] = to
			}
		}
		for n, check := range d.checks[table] {
			check = slices.Clone(check)
			for i := range check {
				if !check[i].word && check[i].text == from {
					check[i].text = to
				}
			}
			d.checks[table][n] = check
		}
		d.rename(func(c column) column {
			if c == (column{table, from}) {
				c.name = to
			}
			return c
		})
	case starts(ts, "alter"):
		if ts = ts[1:]; starts(ts, "column") {
			ts = ts[1:]
		}
		if len(ts) > 3 && starts(ts[1:], "set", "default") {
			d.writes = append(d.writes, sqlWrite{column{table, ts[0].text}, d.values(ts[3:], nil), file})
		}
	}
	return table
}

func (d *schema) rename(to func(column) column) {
	for i := range d.writes {
		d.writes[i].col = to(d.writes[i].col)
		for j := range d.writes[i].values {
			d.writes[i].values[j].col = to(d.writes[i].values[j].col)
		}
	}
}

// define reads a column or a constraint of a table.
func (d *schema) define(table string, ts []lexeme, file string) {
	if len(ts) == 0 {
		return
	}
	called := ""
	if starts(ts, "constraint") {
		called, ts = ts[1].text, ts[2:]
	}
	if d.checks[table] == nil {
		d.checks[table] = map[string][]lexeme{}
	}
	check := func(ts []lexeme, column string) {
		n := called
		if n == "" {
			if n = table + "_check"; column != "" {
				n = table + "_" + column + "_check"
			}
			for i, first := 1, n; d.checks[table][n] != nil; i++ {
				n = first + strconv.Itoa(i)
			}
		}
		d.checks[table][n] = ts[1:closing(ts)]
	}
	switch {
	case starts(ts, "check"):
		// PostgreSQL names it after the column, when it reads one only.
		var one []string
		for _, t := range ts {
			if !t.word && slices.Contains(d.tables[table], t.text) && !slices.Contains(one, t.text) {
				one = append(one, t.text)
			}
		}
		if len(one) != 1 {
			one = []string{""}
		}
		check(ts[1:], one[0])
		return
	case starts(ts, "primary", "key") || starts(ts, "foreign", "key") || starts(ts, "unique") || starts(ts, "exclude") || starts(ts, "like"):
		return
	}
	column1 := ts[0].text
	d.tables[table] = append(d.tables[table], column1)
	for i := 1; i < len(ts); i++ {
		switch {
		case ts[i].is("constraint") && i+1 < len(ts):
			called = ts[i+1].text
		case ts[i].is("check"):
			check(ts[i+1:], column1)
			called = ""
			i += closing(ts[i+1:]) + 1
		case ts[i].is("default"):
			rest := ts[i+1:]
			d.writes = append(d.writes, sqlWrite{column{table, column1}, d.values(rest[:find(rest, "not", "null", "check", "constraint", "references", "unique", "primary")], nil), file})
		}
	}
}

// allowed are the words the CHECKs leave to c, and false when none bounds it: no
// other word can be in the column, whoever writes it.
func (d *schema) allowed(c column) ([]string, bool) {
	var out []string
	bound := false
	for _, check := range d.checks[c.table] {
		for _, must := range split(bare(check), "and") {
			if words, ok := oneOf(must, c.name); ok && (!bound || len(words) < len(out)) {
				out, bound = words, true
			}
		}
	}
	return out, bound
}

// oneOf reads "c in ('A', 'B')", "c = 'A'" and either OR'ed with another of c or
// with "c is null".
func oneOf(ts []lexeme, c string) (out []string, ok bool) {
	for _, either := range split(bare(ts), "or") {
		either = bare(either)
		if len(either) < 3 || either[0].text != c || either[0].word {
			return nil, false
		}
		var list []lexeme
		switch rest := either[1:]; {
		case starts(rest, "is", "null") && len(rest) == 2:
			continue
		case starts(rest, "=") && len(rest) == 2:
			list = rest[1:]
		case starts(rest, "in", "(") && closing(rest[1:]) == len(rest)-2:
			list = rest[2 : len(rest)-1]
		case starts(rest, "=", "any", "(", "array", "["):
			list = rest[5 : len(rest)-2]
		default:
			return nil, false
		}
		for _, w := range split(list, ",") {
			if len(w) == 0 || !w[0].word {
				return nil, false
			}
			out = append(out, w[0].text)
		}
	}
	return out, len(out) > 0
}
