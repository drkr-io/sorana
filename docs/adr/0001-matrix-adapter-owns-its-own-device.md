# Sorana's Matrix adapter is its own Matrix device

To join end-to-end encrypted MatrixRTC calls, Sorana includes an optional Matrix adapter. The adapter runs as a separate device of the assistant's Matrix user, with its own Olm crypto store, and handles call membership, obtaining LiveKit tokens, and generating and distributing media keys. It attaches each call through the same internal API that the generic CallControl service uses. The original plan was for the assistant's existing Matrix client to keep the only device and pass media keys to Sorana. We rejected that because two processes cannot safely share one Olm store. It would also have forced every agent integration to handle Matrix call plumbing.

## Consequences

- When the Matrix adapter is enabled, Sorana keeps persistent state: a crypto store file. The adapter is off by default, so this does not break "no mandatory database".
- Operators must log in and verify an extra device for the assistant's user.
- The core engine stays Matrix-free. Rooms and threads reach the agent only as opaque Session metadata, and the agent integration still maps calls to threads and agent sessions.
