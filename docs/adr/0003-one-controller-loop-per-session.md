# One controller loop per Session, audio kept off the loop

Each Session has a single controller goroutine that owns all of its conversation state: the floor, turns, the response queue, the heard ledger and speculation. Transport, provider and agent goroutines only do I/O. They post events into a two-lane inbox (urgent, then normal) and carry out the controller's commands. Audio frames never pass through the controller. The listener and speaker goroutines handle 20 ms frames, and the two paths where latency matters most use atomics instead of the loop:

- **Barge-in ducking.** The listener sets a duck flag directly on the speaker.
- **Stale audio.** The publisher checks every frame's Generation against the active Generation.

We chose this over actors per component and over shared state behind mutexes. With one owner there are no locks on conversation state, replay with a virtual clock stays deterministic, and loop latency never sits in the audio path.

## Consequences

- Every component takes an injected Clock. Replay advances virtual time and waits until the Session's goroutines are quiescent.
- Each Session's goroutines run under one supervisor tied to the Session context. Hangup cancels the whole tree. A panic ends only that Session.
- **Refinement (lifecycle vocabulary ticket).** During the false-interruption window, playback is ducked and then paused under the same Generation, with no flush. The controller swaps the Generation and flushes only once the interruption is final. A new Generation starts when a Response begins publishing, or on a flush. Reaction audio is exempt from ducking, but it still obeys the Generation check on hangup and flush.
- **Refinement (replay prototype).** The rules below keep replay deterministic. The prototype produced byte-identical logs over 10,000 runs.
  - The Clock interface is only `Now()` and `AfterFunc`. Callbacks only post to an inbox.
  - Quiescence is an in-flight message counter: it is incremented on each post and decremented after the handler returns.
  - Timers at the same instant fire in creation order.
  - The inbox pops the urgent lane first; it is never a bare `select`.
  - Per step, at most one component replies to the controller inline.
  - A component posts at most one controller event per input, because strict lane priority can reorder one producer's events.
  - Stale-timer token checks get their own unit tests, because the virtual clock hides that race.
  - Session code never uses the `time` package directly.
  - Controller state uses ordered slices, never map iteration.
