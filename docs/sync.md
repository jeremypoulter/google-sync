# Syncing (M1)

`gmigrate sync` copies everything, not one item like the M0 spike, and can be
run as often as you like: each run copies only what is not in the new account
yet. Stop it at any point (Ctrl+C, closing the window, a crash, losing the
network) and run the same command again to carry on.

Sign in first (`gmigrate signin old` and `gmigrate signin new`), then:

```powershell
.\gmigrate.exe sync gmail
```

## Gmail

- Every message except drafts and chats is copied, with its labels, read and
  starred state and original date. Spam and Trash are left out unless you add
  `--include-spam-trash`.
- `--label-prefix "Old/"` puts the copied labels under `Old/`. The prefix is
  fixed by the first run; later runs reuse it, and asking for a different one
  is refused so labels do not end up in two places.
- `--workers N` copies N messages at once (default 4). Google limits how fast
  one account can import mail (roughly 50,000 to 100,000 messages a day), so
  more workers do not help much beyond that. When Google says to slow down,
  the tool waits and retries on its own.
- A message already in the new account with the same `Message-ID` header is
  not imported again. That also covers mail sent between the two accounts,
  which is fine (decided 2026-12-14).
- A message that fails is recorded and retried on the next run, up to five
  runs; after that it is only listed in the run's report.
- If Google's daily limit is reached, the run stops cleanly and says so. Run
  it again the next day.

## Where the state lives

`state.db` in the profile folder (`%LOCALAPPDATA%\GMigrate\profiles\<profile>\`)
records every copied item, where each sync got to, and what each run did. It
is not the only record: if it is deleted, the next run checks the new account
for each message's `Message-ID` and copies nothing twice, it is just slower.
