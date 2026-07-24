// Package dedup provides three-state event deduplication (Acquired/InFlight/Done
// plus Overloaded) with explicit outcomes, bounded capacity, and a background
// janitor to keep memory usage bounded over long runs.
package dedup
