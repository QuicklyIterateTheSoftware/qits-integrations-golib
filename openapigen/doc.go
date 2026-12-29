// Command openapigen makes a Go service's HTTP API from its OpenAPI document
// (qits-4859), so that a service that differs from its document does not
// compile. The document, docs/openapi.yml, is the source. The generated
// package, internal/apigen, is committed and never edited, and nothing else
// stands in it. Both places are the same in every repository.
//
// It runs at the repository's root, with the version its go.mod names, and
// <module path> this module's:
//
//	go run <module path>/openapigen generate
//
// "diff" writes nothing and fails when the generated code is stale. "check"
// is diff, and refuses an API beside the generated code; see below.
//
// # Schemas
//
//   - A string enum is a type of its own with one variable per value. Only
//     those and its Parse function, which returns an error, give a value: a
//     literal or a conversion from a string does not compile. The zero value is
//     no value. It is left out of an optional field, and an answer that has it
//     in a required one is not written.
//   - An object is a struct, its fields in the document's order.
//   - A required property is always written. One that may be null
//     (type: [x, "null"]) is a pointer, and nil is written as null. Any other
//     is left out when it is empty: a number, a boolean, a time and an object
//     are pointers for that. A required list that is nil is written as null,
//     so make it empty.
//   - date-time is time.Time, any other string format string.
//   - x-qits-raw: true, a schema without a type, and an object without
//     properties are json.RawMessage: JSON handed on as it came. A merge patch
//     needs it, as a struct does not tell null from absent.
//
// # Operations
//
// Each tag (an operation's first) is an interface with a method per operation,
// and a Register function that puts them on a mux by the document's methods
// and paths:
//
//	MintToken(ctx context.Context, call MintTokenCall) (MintTokenAnswer, error)
//
// A call has a method per parameter, and Body(limit). One that can fail
// returns an error, and the handler decides what to answer: nothing is
// answered for it. A parameter that is given and empty ("?dryRun=") is no
// absent one: it is an error for every type but a string, and a string's
// HasName tells the two apart. An answer is made only by MintToken201(body) and its like,
// one for each status the document has, with that status' body. An error is a
// 500, its body the service's (apicall.Failure); so is an answer that cannot be
// written, as it is encoded before the status is sent.
//
// The Register functions take one apicall.Options, for a service whose callers
// know another way of reading parameters and bodies or of writing answers.
//
// A status whose body is there only sometimes has the body in its content, and
// x-qits-empty: <when there is none> beside it. MintToken400Empty() is then
// the answer without one.
//
// An operation that cannot be typed (an event stream, a file, a web socket)
// says why in the document, x-qits-raw: <reason>, and is then a plain
// http.HandlerFunc, registered like the others. A path parameter that takes the
// rest of the path has x-qits-rest: true.
//
// An operation that the handler of a subtree tells apart itself, as the wire
// protocol of a registry, has x-qits-in-subtree: <reason>. Nothing is generated
// for it, and a subtree under x-qits-subtrees must serve its method. The
// subtree's route is registered by hand, and openapigen.yaml names it.
//
// What has no Go type (a union, a property set of no single type, a keyword
// not named here) fails the generation, with its line.
//
// # Check
//
// "check" needs no setup. In a repository with a go.mod it fails when
//
//   - docs/openapi.yml has no generated code, or stale code;
//   - internal/apigen holds anything else;
//   - code of the repository's programs registers a route itself: whatever
//     hands a pattern and a handler to a func(string, http.Handler) or a
//     func(string, func(http.ResponseWriter, *http.Request)), under any name,
//     found by its type. Tests, and packages only tests import, are not looked
//     at;
//   - no program calls one of the generated Register functions;
//   - a composite literal of a generated struct leaves out a field whose
//     property the document requires, one that may be null included. A field
//     that is added to the document fails here until each literal names it. An
//     empty literal returned beside an error is no answer, and passes.
//
// A route that is no operation is named in openapigen.yaml, with its reason:
//
//	exceptions:
//	  - route: /x/q/
//	    reason: health and the OpenAPI document
//	  - file: internal/proxy/proxy.go
//	    reason: its patterns come from the configuration
//
// A route is the pattern as registered. A file is for patterns that are no
// constants, and excepts only those. An exception nothing needs fails too, and
// an operation of the document cannot be excepted.
//
// "check -left-out <file>" passes a repository that the file names with a
// reason, a map such as "qits-x-goservice: it is replaced". The release step
// has that file, so no repository leaves itself out.
//
// It does not see a handler that tells paths apart itself, a route a library
// registers, or a file another build tag or system needs. Of a struct it does
// not see what "var x T", new, decoding or a conversion leaves empty.
//
// # Words of enums
//
// A text the service stores and answers as an enum has to be one of the enum's.
// The compiler holds Go code to that only behind the Parse function; a stored
// word the document lacks is an HTTP 500 when it is read (qits-5146). "check"
// follows each text that a Parse function gets, itself or through a function
// that is handed it (apicall.Stored), back to every place that names a word:
//
//   - through the Go code: variables, fields, parameters, results, function
//     values and the methods behind an interface;
//   - through the database: the n-th column of a constant query to the n-th
//     target of its Scan, and an INSERT's or UPDATE's words and arguments to the
//     column, in queries and in migrations/*.sql;
//   - a CHECK that lists the words of a column ends the search: no other word is
//     ever in it, whoever wrote it and when.
//
// It fails for each word the enum lacks. One that never gets there, as the query
// leaves it out in a way the check does not read, is named in openapigen.yaml:
//
//	words:
//	  - enum: PreparerCommandState
//	    word: QUEUED
//	    reason: the query reads finished steps only
//
// A word nothing writes any more fails there.
//
// It cannot see
//
//   - what comes from outside: another service's answer, a request's body, JSON
//     in a column, the configuration. "words" names each such place;
//   - rows older than the code in a column without a CHECK, and what a person or
//     another program writes there. "words" names each such column;
//   - SQL that is put together at run time, DO blocks, functions and triggers;
//   - an enum that is no text here: a number, or JSON handed on (x-qits-raw).
//
// # Technical ids
//
// An answer names a project, repository, work item, idea, release request,
// target, application or environment by its readable id, not by its UUID
// (qits-4866). "check" fails for each field that does otherwise and is not
// excepted. "ids" does this part alone, of any repository with a
// docs/openapi.yml, also one that is left out.
//
// It reads the fields of the JSON bodies of the 2xx answers whose value is a
// string or a list of strings, no enum. One is a finding when, the first that
// fits deciding:
//
//   - never, if its description says in its first clause that it is a qualified
//     id, a logical id or a slug, and nowhere UUID, or its name ends with
//     QualifiedId;
//   - it is id, and qualifiedId is beside it, or its schema is named after one of
//     the things and words of form only (TargetCapacityEntry, not
//     TargetAuditRow);
//   - it is releaseRequestId, or another ...requestId with request,
//     requestQualifiedId or qualifiedId beside it: other requests have ids too;
//   - <its name>QualifiedId is beside it, without its Id: supersededBy, subjectId;
//   - it ends with Id or Ids after one of the things: pinTargetId, repoId,
//     catalogId (a repository's), workId, itemId, entityId, epicId, ticketId;
//   - it is relatedTo;
//   - it ends with one of the things, and its format is uuid or its description
//     says UUID in its first clause: project.
//
// An event, run, step, lease, session, comment, attachment, deployment, agent,
// user or peer has no readable id, so its id is no finding. Parameters, request
// bodies, other statuses and event streams are not read.
//
// It cannot see a UUID in a field whose name, format and description do not
// tell (project, principal, deleted), embedded inside a longer text such as a
// path, URL or label, as a key or value of a free map, or in JSON handed on
// (x-qits-raw). Mentioning UUID in the description only catches a field whose
// own name ends with one of the things (such as project); it does not catch a
// technical id inside a path, URL or label, because the check reads the schema
// statically and does not inspect runtime values. Describe a field reported
// wrongly as what it is.
//
// A field that keeps its technical id is named in openapigen.yaml, as the
// finding names it, with its reason:
//
//	technicalIds:
//	  - field: Lease.targetId
//	    reason: other services store it, and a target's name can be used again
//
// One without a reason fails, and so does one that is no finding any more.
package main
