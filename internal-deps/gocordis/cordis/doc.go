// Package cordis implements a Go port of the Cordis plugin framework
// (https://github.com/cordiverse/cordis), a meta-framework of spatiotemporal
// composability: applications are trees of plugins composed by configuration,
// connected through named services and typed events, where every
// registration is reversible.
//
// This port keeps the upstream semantic contracts (see docs/00-core-design.md)
// but is not a line-by-line translation: the JS event loop is replaced by a
// reentrant scheduler lock per context tree, proxy-based property interception
// by explicit Provide/Get, and promise plumbing by goroutines with stdlib
// context cancellation.
//
// The M0 milestone implements the lifecycle core: Plugin mounting, the Fiber
// state machine, effects with LIFO disposal, minimal events, and tracked
// goroutines (ctx.Go). Services (Provide/Get/inject), the five event dispatch
// modes, and the loader reconciliation live in later milestones.
package cordis
