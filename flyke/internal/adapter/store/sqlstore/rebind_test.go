package sqlstore

import "testing"

func TestRebind(t *testing.T) {
	for in, want := range map[string]string{
		`SELECT 1`:            `SELECT 1`,
		`a=? AND b=? LIMIT ?`: `a=$1 AND b=$2 LIMIT $3`,
		`namespace=?1 AND (?2 = '' OR workflow = ?2)`: `namespace=$1 AND ($2 = '' OR workflow = $2)`,
		`x='?' AND y=?`:       `x='?' AND y=$1`,
		`x='it''s ?' AND y=?`: `x='it''s ?' AND y=$1`,
		`VALUES (?,?,?)`:      `VALUES ($1,$2,$3)`,
	} {
		if got := Rebind(in); got != want {
			t.Errorf("Rebind(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestText(t *testing.T) {
	if got := text("a\x00b\xffc"); got != "ab�c" {
		t.Fatalf("text = %q", got)
	}
}
