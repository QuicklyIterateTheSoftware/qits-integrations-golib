// Package entitydocs writes a Go service's entity docs, the two files a Java
// service's @contracts/<application> bundle carries besides its golden
// masters:
//
//   - CheckDiagrams: docs/database/<unit>.md, one Mermaid ER diagram per
//     database, in the format `qits database diagram` writes for a JPA
//     service (the Java counterpart).
//   - CheckExposure: docs/entities.json, the entity exposure map, in the shape
//     qits-arch-rules' EntityExposure writes (formatVersion 3, including
//     per-table backup exclusion via NotBackedUp).
//
// Both are generated from the service's own schema: its migrations, applied
// to an empty schema of a real Postgres (the test package's pgtest), and the
// models sqlc generates from them. A table is an entity; its sqlc model type
// (<import path>.<Type>) names it, as a JPA class names a Java entity.
//
// Each check compares the generated file with the committed one and fails when
// they differ; QITS_GOLDEN_UPDATE=true rewrites the files instead. So the
// gate's test run fails a stale file, and qits-ci's entity-diagram and
// entity-exposure automations regenerate them by running the service's
// TestEntityDiagram and TestEntityExposure in update mode. Use those two test
// names. The release publishes the files when release.yml's contracts section
// names them (entities: docs/entities.json, database: docs/database/).
//
//	var docs = entitydocs.Options{
//		Units: []entitydocs.Unit{{Name: "things", Schema: "migrations"}},
//		Tables: map[string]entitydocs.Marking{
//			"thing":       entitydocs.Domain("getThing", "listThings"),
//			"thing_index": entitydocs.Technical("lookup rows no API hands out"),
//		},
//	}
//
//	func TestEntityDiagram(t *testing.T) {
//		o := docs
//		o.DSN = pgtest.DSN(t)
//		entitydocs.CheckDiagrams(t, o)
//	}
//
//	func TestEntityExposure(t *testing.T) {
//		o := docs
//		o.DSN = pgtest.DSN(t)
//		entitydocs.CheckExposure(t, o)
//	}
//
// The package does not link pact-go, so it needs no CGO.
package entitydocs
