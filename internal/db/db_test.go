package db

import (
	"testing"

	"bookshelf/internal/epub"
)

func TestMigrateAddsReadingStyleToExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser("A", "a@example.com", true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the schema from before reading styles existed.
	if _, err := s.db.Exec(`ALTER TABLE users DROP COLUMN reading_style`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	want := epub.Style{Font: "literata", Line: "1.4"}
	for range 2 { // the second round checks that migrating again keeps the data
		if s, err = Open(dir); err != nil {
			t.Fatal(err)
		}
		got, err := s.ReadingStyle(u.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !got.IsZero() && got != want {
			t.Fatalf("got %+v", got)
		}
		if err := s.UpdateReadingStyle(u.ID, want); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, _ := s.ReadingStyle(u.ID); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
