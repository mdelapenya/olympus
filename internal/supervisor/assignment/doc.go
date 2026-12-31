// Package assignment models supervisor authority and execution as pure transitions.
// Callers supply independently validated policy decisions and positive provider
// facts. The store applies each delta atomically, comparing its full read set.
//
// The transaction boundaries are:
//
//   - A verified negative observation persists a retirement fence and retires
//     any active assignment in its scope. It retains running attempts and
//     possible publication. A verified bound seals one retirement episode.
//   - A request records pending, rejected or queued disposition. Fresh
//     authority can allocate the next generation after all retirement barriers
//     and execution conflicts clear. A new revision cancels undispatched work
//     for the previous checkout within the same generation.
//   - A reservation names one exact ordered event set. Launch authorization
//     records starting before process creation. The runner owns serialization
//     through actual start and records the outcome for the exact LaunchID.
//   - Attempt updates preserve results for old generations. Only current
//     authority and source evidence can advance a turn or add effects.
//   - An independently verified plan approval and separate author grant link
//     one author generation to a plan generation. Changed proposal evidence
//     closes the launch gate until the new approval and grant are verified.
//
// For observations, the snapshot must include both phases of the fence and
// any linked child. A linked child's execution snapshot also includes its parent
// and the parent's fence. A successful no-op returns no upserts and authorizes
// no side effects. An error returns no delta.
package assignment
