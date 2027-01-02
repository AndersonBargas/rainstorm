package rainstorm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndersonBargas/rainstorm/v6/codec/aes"
	"github.com/AndersonBargas/rainstorm/v6/codec/json"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type bPosition struct{ ID, JobTitle, Country, Level, Code, ReportsTo, From string }
type bEmployee struct{ ID, Name, Login, PositionID, From string }
type bReview struct{ ID, EmployeeID, Period, Rating, Summary, Status string }
type bKnows struct{ ID, EmployeeID, SkillID, Proficiency, Source string }
type bSkill struct{ ID, Name, Category string }

// TestMeasureProjection prints times for the Queries of the Talent example of Terure.
// Set PROJECTION_PEOPLE to the size of the company.
func TestMeasureProjection(t *testing.T) {
	people := 0
	_, _ = fmt.Sscan(os.Getenv("PROJECTION_PEOPLE"), &people)
	if people == 0 {
		t.Skip("PROJECTION_PEOPLE is not set")
	}
	const ofSkills = 200
	ctx := context.Background()
	sealed, err := aes.NewAES(json.Codec, []byte("0123456789abcdef0123456789abcdef"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "p.db")
	open := func() *DB {
		db, err := Open(ctx, path, Codec(sealed), KeepMemory(2<<30), BoltOptions(0o600, &bolt.Options{InitialMmapSize: 1 << 30}))
		require.NoError(t, err)
		return db
	}
	db := open()
	id := func(k string, i int) string { return fmt.Sprintf("01HZ%s%020d", k, i) }
	ratings := []string{"Exceeds expectations", "Meets expectations", "Below expectations"}
	levels := []string{"Beginner", "Intermediate", "Advanced", "Expert"}
	position := func(i int) *bPosition {
		return &bPosition{id("PO", i), fmt.Sprint("Job ", i%300), fmt.Sprintf("Country %02d", i%14), fmt.Sprintf("L%d", i%9), fmt.Sprint("P", i), id("PO", i/10), "2027-01-01"}
	}
	employee := func(i int) *bEmployee {
		e := &bEmployee{id("EM", i), fmt.Sprint("Pessoa ", i), fmt.Sprint("p", i), id("PO", i), "2027-01-01"}
		if i%100 == 99 {
			e.From = "2027-02-01" // one in a hundred begins on that day
		}
		return e
	}
	review := func(i, n int) *bReview {
		return &bReview{id("RV", i), id("EM", i), "2026", ratings[n%3], "text", "Shared"}
	}
	knows := func(i, j int) *bKnows {
		return &bKnows{id("SR", 2*i+j), id("EM", i), id("SK", (i*7+j*31)%ofSkills), levels[(i+j)%4], "Self"}
	}
	require.NoError(t, db.WriteTransaction(ctx, func(n Node) error {
		for i := range ofSkills {
			_ = n.Save(ctx, &bSkill{id("SK", i), fmt.Sprint("Skill ", i), "C"})
		}
		for i := range people {
			for _, v := range []any{position(i), employee(i), review(i, i), knows(i, 0), knows(i, 1)} {
				if err := n.Save(ctx, v); err != nil {
					return err
				}
			}
		}
		return nil
	}))
	require.NoError(t, db.Close())
	db = open()
	defer db.Close()

	positions := RecordsOf(nil, &bPosition{}, "projection", decoded[bPosition])
	employees := RecordsOf(nil, &bEmployee{}, "projection", decoded[bEmployee])
	reviews := RecordsOf(nil, &bReview{}, "projection", decoded[bReview])
	records := RecordsOf(nil, &bKnows{}, "projection", decoded[bKnows])
	skills := RecordsOf(nil, &bSkill{}, "projection", decoded[bSkill])

	// Who is here, and what an Access Rule asks about them.
	type scope struct{ country, level string }
	here := Project(employees, []Source{positions}, func(c *Cell, r any) error {
		e := r.(*bEmployee)
		if c.Reached(e.From) {
			s := scope{}
			if p, ok := c.Get(positions, e.PositionID).(*bPosition); ok {
				s = scope{p.Country, p.Level}
			}
			c.Row(s)
		}
		return nil
	})
	isHere := RowsOf(here)
	performance := Project(reviews, []Source{isHere}, func(c *Cell, r any) error {
		v := r.(*bReview)
		s, _ := c.Get(isHere, v.EmployeeID).(scope)
		c.Add(s.country + "\x00" + s.level + "\x00" + v.Rating)
		return nil
	})
	known := Project(records, []Source{isHere}, func(c *Cell, r any) error {
		if k := r.(*bKnows); c.Get(isHere, k.EmployeeID) != nil {
			advanced := int64(0)
			if k.Proficiency == "Advanced" || k.Proficiency == "Expert" {
				advanced = 1
			}
			c.Add(k.SkillID, advanced)
		}
		return nil
	})
	perSkill := TotalsOf(known)
	overview := Project(skills, []Source{perSkill}, func(c *Cell, r any) error {
		s := r.(*bSkill)
		row := skillRow{Name: s.Name}
		if total, ok := c.Get(perSkill, s.ID).(Total); ok {
			row.People, row.Advanced = total.Count, total.Sums[0]
		}
		c.Row(row)
		return nil
	})
	// The name of its skill in each record: one skill changes many rows.
	named := Project(records, []Source{skills}, func(c *Cell, r any) error {
		if s, ok := c.Get(skills, r.(*bKnows).SkillID).(*bSkill); ok {
			c.Row(s.Name)
		}
		return nil
	})

	today := "2027-01-02"
	countries, from := "Country 03", "L3"
	ratingsOf := func(limited bool) map[string]int64 {
		out := map[string]int64{}
		groups, err := performance.Totals(ctx, db, today)
		require.NoError(t, err)
		for _, g := range groups {
			p := strings.Split(g.ID, "\x00")
			if !limited || p[0] == countries && p[1] >= from {
				out[p[2]] += g.Value.(Total).Count
			}
		}
		return out
	}
	q1 := func() { ratingsOf(false) }
	q2 := func() { _, err := overview.Rows(ctx, db, today); require.NoError(t, err) }
	q4 := func() { ratingsOf(true) }
	q5 := func() { _, err := named.Rows(ctx, db, today); require.NoError(t, err) }

	heap := func() float64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return float64(m.HeapAlloc) / (1 << 20)
	}
	all := []*Projection{here, performance, known, overview, named}
	measure := func(what string, times int, before func(i int), ask func()) {
		t.Helper()
		var took []time.Duration
		for _, p := range all {
			p.workedCells()
		}
		for i := range times {
			if before != nil {
				before(i)
			}
			began := time.Now()
			ask()
			took = append(took, time.Since(began))
		}
		slices.Sort(took)
		cells := int64(0)
		for _, p := range all {
			cells += p.workedCells()
		}
		fmt.Printf("%-62s %9.3f ms  worst %9.3f  cells %d\n", what, ms(took[times/2]), ms(took[times-1]), cells/int64(times))
	}
	save := func(v any) { require.NoError(t, db.Save(ctx, v)) }
	load := func() {
		for _, k := range []Source{positions, employees, reviews, records, skills} {
			_, err := k.(*recordsSource).list(ctx, db)
			require.NoError(t, err)
		}
	}

	h := heap()
	measure("after opening: records into memory (Kept)", 1, nil, load)
	h1 := heap()
	fmt.Printf("memory of the records: %.0f MiB\n", h1-h)
	measure("1 ratings, first read with the records there", 1, nil, q1)
	h2 := heap()
	fmt.Printf("memory of the projections of 1 and 4: %.0f MiB\n", h2-h1)
	measure("2 skills, first read", 1, nil, q2)
	h3 := heap()
	fmt.Printf("memory of the projections of 2 besides: %.0f MiB\n", h3-h2)
	measure("5 skill names in 160 thousand rows, first read", 1, nil, q5)
	fmt.Printf("memory of the projection of 5: %.0f MiB\n", heap()-h3)

	for _, q := range []struct {
		name string
		ask  func()
	}{{"1 ratings", q1}, {"2 skills", q2}, {"4 ratings in my care", q4}} {
		measure(q.name+": nothing changed", 500, nil, q.ask)
		measure(q.name+": one review changed", 20, func(i int) { save(review(i*100, i*100+1)) }, q.ask)
		measure(q.name+": one skill record changed", 20, func(i int) { k := knows(i*100+1, 0); k.SkillID = id("SK", i); save(k) }, q.ask)
		measure(q.name+": one login changed (stops at the person)", 20, func(i int) { e := employee(i*100 + 2); e.Login += "x"; save(e) }, q.ask)
		measure(q.name+": one position to another country", 20, func(i int) { p := position(i*100 + 3); p.Country = "Country 13"; save(p) }, q.ask)
		round := 0
		measure(q.name+": 5000 people to another position, in one transaction", 3, func(i int) {
			round++
			require.NoError(t, db.WriteTransaction(ctx, func(n Node) error {
				for k := range min(5000, people) {
					e := employee(k)
					e.PositionID = id("PO", (k+round)%people)
					_ = n.Save(ctx, e)
				}
				return nil
			}))
		}, q.ask)
	}
	measure("5 a skill gets another name, in its rows", 10, func(i int) { save(&bSkill{id("SK", i), fmt.Sprint("Another ", i), "C"}) }, q5)
	day := 0
	q2()
	measure("2 the day turns and nobody begins", 3, func(int) { day++; today = fmt.Sprintf("2027-01-%02d", 2+day) }, q2)
	measure("2 the day turns and one person in a hundred begins", 1, func(int) { today = "2027-02-01" }, q2)

	// The same from nothing, with the records in memory, and the same answers.
	var plain map[string]int64
	loop := func(limited bool) func() {
		return func() {
			plain = map[string]int64{}
			ps, _ := positions.(*recordsSource).list(ctx, db)
			es, _ := employees.(*recordsSource).list(ctx, db)
			rs, _ := reviews.(*recordsSource).list(ctx, db)
			mine := map[string]bool{}
			if limited {
				at := map[string]bool{}
				for _, r := range ps {
					p := r.Value.(*bPosition)
					at[p.ID] = p.Country == countries && p.Level >= from
				}
				for _, r := range es {
					e := r.Value.(*bEmployee)
					mine[e.ID] = e.From <= today && at[e.PositionID]
				}
			}
			for _, r := range rs {
				if v := r.Value.(*bReview); !limited || mine[v.EmployeeID] {
					plain[v.Rating]++
				}
			}
		}
	}
	measure("1 a plain Go loop over the records in memory", 9, nil, loop(false))
	require.Equal(t, plain, ratingsOf(false))
	measure("4 a plain Go loop over the records in memory", 9, nil, loop(true))
	require.Equal(t, plain, ratingsOf(true))
	var plainSkills map[string]skillRow
	measure("2 a plain Go loop over the records in memory", 9, nil, func() {
		plainSkills = map[string]skillRow{}
		es, _ := employees.(*recordsSource).list(ctx, db)
		ks, _ := records.(*recordsSource).list(ctx, db)
		ss, _ := skills.(*recordsSource).list(ctx, db)
		in, count, advanced := map[string]bool{}, map[string]int64{}, map[string]int64{}
		for _, r := range es {
			e := r.Value.(*bEmployee)
			in[e.ID] = e.From <= today
		}
		for _, r := range ks {
			if k := r.Value.(*bKnows); in[k.EmployeeID] {
				count[k.SkillID]++
				if k.Proficiency == "Advanced" || k.Proficiency == "Expert" {
					advanced[k.SkillID]++
				}
			}
		}
		for _, r := range ss {
			s := r.Value.(*bSkill)
			plainSkills[s.ID] = skillRow{s.Name, count[s.ID], advanced[s.ID]}
		}
	})
	rows, err := overview.Rows(ctx, db, today)
	require.NoError(t, err)
	got := map[string]skillRow{}
	for _, r := range rows {
		got[r.ID] = r.Value.(skillRow)
	}
	require.Equal(t, plainSkills, got)

	// What a save costs. On reading the projections add nothing to it. To keep them on
	// writing, the rows go to the file in the same transaction.
	none := open2(t, ctx, sealed)
	measure("save a review, in a database without projections", 50, nil, func() { require.NoError(t, none.Save(ctx, review(1, 1))) })
	n := 0
	measure("save a review, with the five projections in use", 50, nil, func() { n++; save(review(n, n+1)) })
	for _, changed := range []int{3, people * 2 / ofSkills, people} {
		measure(fmt.Sprintf("save a review and write %d rows in the same transaction", changed), 5, nil, func() {
			n++
			require.NoError(t, db.WriteTransaction(ctx, func(tx Node) error {
				if err := tx.Save(ctx, review(n, n+1)); err != nil {
					return err
				}
				for k := range changed {
					if err := tx.Set(ctx, "rows", id("SR", k*(people*2/changed)), fmt.Sprint("Skill ", n)); err != nil {
						return err
					}
				}
				return nil
			}))
		})
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (s *recordsSource) list(ctx context.Context, n Node) ([]*KeptRecord, error) {
	return n.From(s.path...).Kept(ctx, s.data, s.as, s.make)
}

func open2(t *testing.T, ctx context.Context, c *aes.AES) *DB {
	db, err := Open(ctx, filepath.Join(t.TempDir(), "q.db"), Codec(c))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}
