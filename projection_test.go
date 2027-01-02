package rainstorm

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"

	"github.com/AndersonBargas/rainstorm/v6/codec/aes"
	"github.com/AndersonBargas/rainstorm/v6/codec/json"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type pPerson struct {
	ID, Name, Area, Phone, From string
}
type pSkill struct {
	ID, Name string
}
type pKnows struct {
	ID, Person, Skill, Level string
}

func decoded[T any](_ string, decode func(any) error) (any, error) {
	v := new(T)
	return v, decode(v)
}

// skillsModel is an overview of skills, over the totals of what people know, over who
// is here on a day.
func skillsModel() (here, known, overview *Projection) {
	people := RecordsOf(nil, &pPerson{}, "projection", decoded[pPerson])
	knows := RecordsOf(nil, &pKnows{}, "projection", decoded[pKnows])
	skills := RecordsOf(nil, &pSkill{}, "projection", decoded[pSkill])

	here = Project(people, nil, func(c *Cell, r any) error {
		if c.Reached(r.(*pPerson).From) {
			c.Row(true)
		}
		return nil
	})
	isHere := RowsOf(here)
	known = Project(knows, []Source{isHere}, func(c *Cell, r any) error {
		k := r.(*pKnows)
		if c.Get(isHere, k.Person) != nil {
			advanced := int64(0)
			if k.Level == "Advanced" {
				advanced = 1
			}
			c.Add(k.Skill, advanced)
		}
		return nil
	})
	totals := TotalsOf(known)
	overview = Project(skills, []Source{totals}, func(c *Cell, r any) error {
		s := r.(*pSkill)
		t, _ := c.Get(totals, s.ID).(Total)
		row := skillRow{s.Name, t.Count, 0}
		if t.Count > 0 {
			row.Advanced = t.Sums[0]
		}
		c.Row(row)
		return nil
	})
	return here, known, overview
}

type skillRow struct {
	Name             string
	People, Advanced int64
}

// skillsFromNothing works the same out as a plain program.
func skillsFromNothing(t testing.TB, n Node, today string) map[string]skillRow {
	ctx := context.Background()
	var people []pPerson
	var knows []pKnows
	var skills []pSkill
	for _, to := range []any{&people, &knows, &skills} {
		if err := n.All(ctx, to); err != nil {
			require.ErrorIs(t, err, ErrNotFound)
		}
	}
	here, out := map[string]bool{}, map[string]skillRow{}
	for _, p := range people {
		here[p.ID] = p.From <= today
	}
	for _, s := range skills {
		row := skillRow{Name: s.Name}
		for _, k := range knows {
			if k.Skill == s.ID && here[k.Person] {
				row.People++
				if k.Level == "Advanced" {
					row.Advanced++
				}
			}
		}
		out[s.ID] = row
	}
	return out
}

func sameSkills(t testing.TB, p *Projection, n Node, today string) {
	t.Helper()
	rows, err := p.Rows(context.Background(), n, today)
	require.NoError(t, err)
	got := map[string]skillRow{}
	for i, r := range rows {
		got[r.ID] = r.Value.(skillRow)
		require.True(t, i == 0 || rows[i-1].ID < r.ID)
	}
	require.Equal(t, skillsFromNothing(t, n, today), got)
}

func TestProjectionIsWhatAPlainProgramGives(t *testing.T) {
	for _, memory := range []int{defaultKeepMemory, 0} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			ctx := context.Background()
			sealed, err := aes.NewAES(json.Codec, []byte("0123456789abcdef0123456789abcdef"))
			require.NoError(t, err)
			// A transaction stays open during writes, so the file must not need to grow.
			db, err := Open(ctx, filepath.Join(t.TempDir(), "p.db"), Codec(sealed), KeepMemory(memory),
				BoltOptions(0600, &bolt.Options{InitialMmapSize: 1 << 26, NoSync: true}))
			require.NoError(t, err)
			defer db.Close()
			_, _, overview := skillsModel()
			r := rand.New(rand.NewSource(7))
			id := func(n int) string { return fmt.Sprintf("%03d", r.Intn(n)) }
			day := func() string { return fmt.Sprintf("2027-01-%02d", 1+r.Intn(28)) }
			write := func(n Node) error {
				var err error
				switch r.Intn(12) {
				case 0, 1, 2:
					err = n.Save(ctx, &pPerson{ID: id(40), Name: id(99), From: day()})
				case 3:
					err = n.DeleteStruct(ctx, &pPerson{ID: id(40)})
				case 4, 5, 6, 7:
					err = n.Save(ctx, &pKnows{ID: id(200), Person: id(40), Skill: id(9), Level: []string{"Basic", "Advanced"}[r.Intn(2)]})
				case 8:
					err = n.DeleteStruct(ctx, &pKnows{ID: id(200)})
				case 9:
					err = n.Save(ctx, &pSkill{ID: id(9), Name: id(99)})
				case 10:
					err = n.DeleteStruct(ctx, &pSkill{ID: id(9)})
				case 11:
					if r.Intn(20) == 0 {
						err = n.Drop(ctx, &pKnows{})
					}
				}
				if errors.Is(err, ErrNotFound) || err != nil && err.Error() == "rainstorm drop: bucket not found" {
					return nil
				}
				return err
			}
			undo := errors.New("undo")
			for range 300 {
				today := day()
				older, err := db.bolt.Begin(false)
				require.NoError(t, err)
				defer func() { _ = older.Rollback() }() // also when a check fails
				err = db.WriteTransaction(ctx, func(n Node) error {
					for range 1 + r.Intn(6) {
						if err := write(n); err != nil {
							return err
						}
						if r.Intn(4) == 0 {
							sameSkills(t, overview, n, today)
						}
					}
					if r.Intn(5) == 0 {
						return undo
					}
					return nil
				})
				if !errors.Is(err, undo) {
					require.NoError(t, err)
				}
				if r.Intn(3) > 0 {
					sameSkills(t, overview, db, today)
				}
				on, err := db.transactionNode(older)
				require.NoError(t, err)
				sameSkills(t, overview, on, day())
				require.NoError(t, older.Rollback())
			}
		})
	}
}

func (p *Projection) workedCells() (n int64) {
	for _, in := range p.at {
		n += in.worked.Swap(0)
	}
	return n
}

func TestBubbleStopsWhereTheResultIsTheSame(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "p.db"))
	require.NoError(t, err)
	defer db.Close()
	for i := range 50 {
		require.NoError(t, db.Save(ctx, &pPerson{ID: fmt.Sprintf("%03d", i), From: "2027-01-01"}))
		require.NoError(t, db.Save(ctx, &pSkill{ID: fmt.Sprintf("%03d", i)}))
		require.NoError(t, db.Save(ctx, &pKnows{ID: fmt.Sprintf("%03d", i), Person: fmt.Sprintf("%03d", i), Skill: "001"}))
	}
	here, known, overview := skillsModel()
	check := func(today string, cells ...int64) {
		t.Helper()
		sameSkills(t, overview, db, today)
		require.Equal(t, cells, []int64{here.workedCells(), known.workedCells(), overview.workedCells()})
	}
	check("2027-01-02", 50, 50, 50)
	check("2027-01-02", 0, 0, 0)

	// Who changes the phone is still here.
	require.NoError(t, db.Save(ctx, &pPerson{ID: "007", Phone: "1", From: "2027-01-01"}))
	check("2027-01-02", 1, 0, 0)
	// Who begins on another day is not.
	require.NoError(t, db.Save(ctx, &pPerson{ID: "007", From: "2027-01-05"}))
	check("2027-01-02", 1, 1, 1)
	// Days go by, and nobody writes.
	check("2027-01-03", 0, 0, 0)
	check("2027-01-05", 1, 1, 1)
	check("2027-01-04", 1, 1, 1)
}

func TestProjectionWithManyAtOnce(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "p.db"))
	require.NoError(t, err)
	defer db.Close()
	_, _, overview := skillsModel()
	require.NoError(t, db.Save(ctx, &pSkill{ID: "001"}))
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 40 {
				_ = db.Save(ctx, &pPerson{ID: fmt.Sprint(g, i), From: "2027-01-01"})
				_ = db.Save(ctx, &pKnows{ID: fmt.Sprint(g, i), Person: fmt.Sprint(g, i), Skill: "001"})
			}
		}()
		go func() {
			defer wg.Done()
			for range 60 {
				_ = db.ReadTransaction(ctx, func(n Node) error { sameSkills(t, overview, n, "2027-01-02"); return nil })
			}
		}()
	}
	wg.Wait()
	sameSkills(t, overview, db, "2027-01-02")
}
