package engine

import (
	"testing"
)

func TestSystemDatabasesAreRefusedPerEngine(t *testing.T) {
	cases := []struct {
		engine string
		system []string
		usable string
	}{
		{MySQL, []string{"information_schema", "performance_schema", "mysql", "sys"}, "shop"},
		{MariaDB, []string{"information_schema", "performance_schema", "mysql", "sys"}, "shop"},
		{PostgreSQL, []string{"postgres", "template0", "template1"}, "appdb"},
		{MongoDB, []string{"admin", "config", "local"}, "orders"},
	}
	for _, c := range cases {
		for _, name := range c.system {
			if !IsSystemDatabase(c.engine, name) {
				t.Fatalf("%s %s is not refused", c.engine, name)
			}
		}
		if IsSystemDatabase(c.engine, c.usable) {
			t.Fatalf("%s %s was refused", c.engine, c.usable)
		}
		if len(SystemDatabases(c.engine)) != len(c.system) {
			t.Fatalf("%s list %+v", c.engine, SystemDatabases(c.engine))
		}
	}
	// MySQL catalog names are matched without case, as the server reports them
	// in either case depending on the platform.
	if !IsSystemDatabase(MySQL, "MYSQL") {
		t.Fatal("MYSQL is not refused")
	}
	// The returned list is a copy, so a caller cannot widen the refusal.
	SystemDatabases(MySQL)[0] = "shop"
	if !IsSystemDatabase(MySQL, "information_schema") {
		t.Fatal("the system list is not a copy of the rule")
	}
}

func TestSplitSystemDatabasesMovesRefusedNames(t *testing.T) {
	found := splitSystemDatabases(MySQL, Discovery{
		Engine: MySQL,
		Databases: []DatabaseInfo{
			{Name: "shop", Tables: 2, Rows: 10},
			{Name: "sys"},
			{Name: "crm", Tables: 1},
			{Name: "mysql"},
			{Name: "shop"},
		},
	})
	if len(found.Databases) != 3 {
		t.Fatalf("selectable %+v", found.Databases)
	}
	for _, row := range found.Databases {
		if IsSystemDatabase(MySQL, row.Name) {
			t.Fatalf("%s stayed selectable", row.Name)
		}
	}
	if len(found.System) != 2 || found.System[0] != "mysql" || found.System[1] != "sys" {
		t.Fatalf("system %+v", found.System)
	}
}

func TestParseMySQLCatalogStats(t *testing.T) {
	out := "shop\t2\t12000\ncrm\t0\t0\n\nbad\n"
	rows := parseMySQLCatalogStats(out)
	if len(rows) != 2 {
		t.Fatalf("%+v", rows)
	}
	if rows[0].Name != "shop" || rows[0].Tables != 2 || rows[0].Rows != 12000 {
		t.Fatalf("%+v", rows[0])
	}
	if rows[1].Name != "crm" || rows[1].Tables != 0 || rows[1].Rows != 0 {
		t.Fatalf("%+v", rows[1])
	}
}

func TestSnapshotPositionDefaultsToNoPosition(t *testing.T) {
	pos := ReadSnapshotPosition(t.Context(), Source{Engine: "unknown"})
	if pos.Kind != "none" || pos.ReadAt.IsZero() {
		t.Fatalf("%+v", pos)
	}
}
