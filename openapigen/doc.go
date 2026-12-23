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
package main
