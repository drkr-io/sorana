# Sorana

Sorana is a real-time conversational voice engine that gives an external text agent natural, interruptible, full-duplex voice conversations.

## Language

### Parties

**Agent**:
The external program that decides what to say. It connects to Sorana and owns reasoning, memory, tools and personality.
_Avoid_: bot, LLM, client (when meaning the agent)

**Integration**:
A component that connects an external system to Sorana and maps that system's concepts (rooms, threads, framework sessions) onto Sorana's generic ones. It can be the agent itself, a plugin inside an agent framework, or an in-process transport adapter.
_Avoid_: bridge, connector

**Participant**:
A party whose audio Sorana receives in a Session. It is identified by a stable participant identity that is separate from any display name.
_Avoid_: user (when meaning the identity), speaker

**Principal**:
An authenticated caller of Sorana's gRPC services, identified by its mTLS certificate identity or by its Unix-socket peer UID. It holds one or more scopes. Sessions are bound to a Principal, not to a connection.
_Avoid_: client, user, token

### Calls

**Session**:
One call as Sorana handles it, from Attach until it ends. It carries generic identifiers and opaque metadata from the Integration.
_Avoid_: call (inside Sorana), room, conversation, thread

**Attach**:
The act of bringing a call into Sorana as a new Session by supplying a Join descriptor.
_Avoid_: join (for the Sorana-level act), connect

**Join descriptor**:
The transport-neutral information Sorana needs to take part in a call's media: one or more media endpoints (each with its address, credentials and purpose, publish or subscribe), plus the media encryption mode and keys.
_Avoid_: join info, room config

**Matrix adapter**:
Sorana's optional Matrix integration. It takes part in MatrixRTC calls as its own device of the assistant's Matrix user and attaches those calls as Sessions.
_Avoid_: Matrix bridge, Matrix bot

**Grace window**:
The time after an agent disconnect during which the same Principal can reconnect and resume its Sessions without losing them.
_Avoid_: timeout, reconnect window

### Conversation

**Turn**:
One span of user speech, from when it starts until it is committed, possibly with pauses in between. It can reopen at most once, and only before any of its Response audio has been published.
_Avoid_: utterance, message

**Transcript revision**:
A number per Turn that only ever increases, identifying one version of its transcript. Each revision is either partial or committed.
_Avoid_: version, sequence

**User backchannel**:
Short user speech during assistant playback that stays below the interruption threshold. It is counted, but it is not a Turn and is not transcribed.
_Avoid_: interruption, Reaction (which is the assistant's)

**Draft**:
An uncommitted Transcript revision that Sorana offers the agent under opt-in speculation. A Response to it stays unplayable until the Turn commits with matching text.
_Avoid_: speculative turn, preview

**Response**:
One unit of agent speech, either solicited (tied to a Turn) or unsolicited, with a priority and an expiry.
_Avoid_: reply, answer, utterance

**Reaction**:
A short non-verbal or backchannel sound. It never takes the Floor and never counts as heard text.
_Avoid_: backchannel response, filler

**Floor**:
The current right to speak in the conversation, held by the user, by the assistant for one Response at a time, or by nobody.
_Avoid_: turn (when meaning the right to speak)

### Delivery

**Expression**:
Delivery metadata at a point in a Response's text that asks the voice for a non-verbal sound, an emotion, a style or a pause. Each voice renders it in its own syntax, or drops it if unsupported; it never appears in the text.
_Avoid_: tag, emotion tag

**Delivery stage**:
How far a Response's text has progressed: generated, submitted, synthesised, published or heard. Each stage is measured as an offset in Unicode code points.
_Avoid_: status, progress

**Heard estimate**:
The estimated text and audio the participant actually heard, with a confidence class of complete, timestamped or interpolated.
_Avoid_: played, spoken

**Heard ledger**:
The per-Session record of each Response's Delivery stages and Heard estimate.
_Avoid_: transcript, history

**Delivery report**:
What the agent is told when a Response ends with only part of its audio delivered.
_Avoid_: truncation event
