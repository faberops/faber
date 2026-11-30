// Package codemode provides a strictly hermetic pure-Go Starlark runtime
// for read-only multi-tool composition, in-memory filtering, bounded
// concurrent batch execution, and progressive schema discovery.
//
// Scripts run with zero filesystem access, zero network sockets, zero
// subprocess execution, disabled load() statements, no while loops, no
// recursion, and hard execution step, wall-clock timeout, nested tool call,
// output size, and batch concurrency budgets.
package codemode
