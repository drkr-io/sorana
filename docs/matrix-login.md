# Provisioning the Matrix device

The Matrix adapter runs as its own device of the assistant's Matrix user ([ADR 0001](adr/0001-matrix-adapter-owns-its-own-device.md)). `sorana matrix login` creates and verifies that device once.

## Before you start

- The assistant's user already has cross-signing and recovery (secret storage) set up, for example in Element: Settings → Encryption → Recovery. `sorana matrix login` never creates or resets cross-signing. If the user has none, or secret storage holds keys other than the published ones, the command fails and changes nothing.
- The config has a `matrix` section:

  ```yaml
  matrix:
    homeserver: https://matrix.example.org
    user_id: "@assistant:example.org"
    data_dir: /var/lib/sorana/matrix
    allow_users: ["@caller:example.org"]
    # device_name: Sorana              # optional display name
    # password: {env: SORANA_MATRIX_PASSWORD}  # optional; prompted when unset
  ```

Replace the example IDs with the assistant and caller identities. **An empty `allow_users` answers nobody.** Start with a two-person direct room. For other rooms, `allow_rooms` lists additional room IDs; it does not replace the user allowlist. The connected agent must accept the ring before `ring_timeout` (default 30 seconds).

Use the same Unix account and persistent data directory for provisioning and serving. Protect both the credentials and the crypto store. See [operator setup](operators.md) for speech providers and agent permissions.

## Logging in

```sh
sorana matrix login -config /etc/sorana/config.yaml
```

The command asks for the password (unless `matrix.password` is set) and the recovery key. Input is not echoed on a terminal. When stdin is not a terminal, each value is read as one line, in that order. For single sign-on, add `-sso`: open the printed URL, sign in, and paste the `loginToken` value from the address bar of the page it redirects to.

The command then:

1. logs in a new device;
2. creates the crypto store `crypto.db` (mode 0600) in `data_dir`;
3. decrypts the cross-signing keys from secret storage with the recovery key, checks that they are the published ones, and signs the new device with them;
4. writes `credentials.json` (mode 0600) with the access token, device ID and the crypto store's pickle key.

The recovery key is used only in memory and is never written anywhere. If any step fails, the new device is logged out and the crypto store removed, so the command can simply be run again. It refuses to run when `credentials.json` or `crypto.db` already exists. To replace the device, log it out in a Matrix client, then delete both files.

## Manual verification

The automated tests check the flow against a fake homeserver, and optionally against a local Synapse. Whether other clients show the device as verified must be checked by hand once per deployment:

1. In a client signed in as the assistant's user (for example Element: Settings → Sessions), the new device appears under its `device_name` and is marked verified.
2. Other devices of the user are still verified, which shows that cross-signing was not reset.
3. In a client signed in as a user who has verified the assistant, the assistant's new device shows as trusted, with no "unverified session" warning.

## Opt-in Synapse test

`TestSynapseProvision` in `internal/matrix` runs the whole flow against a real homeserver. Use a throwaway account on a local Synapse:

```sh
SORANA_TEST_SYNAPSE_URL=http://localhost:8008 \
SORANA_TEST_SYNAPSE_USER=@sorana-test:localhost \
SORANA_TEST_SYNAPSE_PASSWORD=... \
go test -run TestSynapseProvision ./internal/matrix/
```

If the account has no cross-signing, the test sets it up from a separate bootstrap device. If it already has cross-signing, also set `SORANA_TEST_SYNAPSE_RECOVERY_KEY`. The test logs out the devices it creates.
