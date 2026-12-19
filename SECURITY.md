# Security policy

## Reporting a vulnerability

Report vulnerabilities privately through GitHub's private vulnerability reporting: open the [Security tab of drkr-io/sorana](https://github.com/drkr-io/sorana/security) and choose **Report a vulnerability**. Do not open a public issue or pull request for a security problem.

Include the affected version or commit, a description of the impact, and steps or a proof of concept to reproduce it. You will get an acknowledgement in the advisory thread; the fix and advisory are coordinated there before anything is disclosed publicly.

## Scope

In scope is everything in this repository:

- the engine (the `drkr.io/sorana` Go library, including audio, transport and inference provider handling);
- the daemon and its configuration, release artifacts and container image (`ghcr.io/drkr-io/sorana`);
- the Matrix adapter (signalling, call handling and media);
- the agent protocol (`sorana.v1`, the `drkr.io/sorana/api` module) and its server side, including the Unix socket and mTLS listeners.

Issues in the client libraries and the Hermes integration belong to their own repositories ([sorana-client-go](https://github.com/drkr-io/sorana-client-go), [sorana-client-python](https://github.com/drkr-io/sorana-client-python), [sorana-hermes](https://github.com/drkr-io/sorana-hermes)); report them there the same way. Vulnerabilities in third-party dependencies should go upstream, unless Sorana's use of the dependency is what makes them exploitable.

## Supported versions

Only the latest release receives security fixes. Upgrade to it before reporting, and confirm the problem still reproduces there.
