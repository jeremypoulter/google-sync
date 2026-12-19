# Syncing (M1)

`gmigrate sync` copies everything, not one item like the M0 spike, and can be
run as often as you like: each run copies only what is not in the new account
yet. Stop it at any point (Ctrl+C, closing the window, a crash, losing the
network) and run the same command again to carry on.

## The window

On Windows, double-click `gmigrate.exe` (or run `gmigrate gui`) to get a
step-by-step window: welcome, sign in to the old account, sign in to the
new account, check space, choose what to copy, copy (with progress, a log
and a Stop button), and a report with a button to open each run's CSV.
After the first run it opens straight at "Choose", so syncing again is two
clicks. Several people: start it with `gmigrate gui --profile NAME` from a
shortcut per person.

It needs Microsoft Edge WebView2, which Windows 10 and 11 already have. The
window follows the system's light or dark setting.

The commands below do the same from a terminal.

## Commands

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
- The first run checks every message. Later runs read Gmail's change history
  since the last run, so they take seconds when little has changed:
  - new mail is copied;
  - label changes in the old account (read/unread, starred, archived, user
    labels) are mirrored onto the copy. Only the change is applied, so labels
    you add or remove in the new account yourself are left alone;
  - messages deleted, or moved to Trash or Spam, in the old account are
    **kept** in the new one and listed in the run's report.
  Gmail keeps that history for about a week. If more time has passed, the run
  says so and checks every message instead, which copies nothing twice and
  brings the labels of earlier copies up to date. The same full check runs
  once when `--include-spam-trash` is first turned on.
- A message that fails is recorded and retried on the next run, up to five
  runs; after that it is no longer retried, and the end of each run lists
  those messages with their last error.
- If Google's daily limit is reached, the run stops cleanly and says so. Run
  it again the next day.

## Drive

```powershell
.\gmigrate.exe sync drive
```

- Copies every file and folder the old account **owns** in My Drive, keeping
  the folder tree. Files shared with the old account by other people, and
  shared drives, are not copied (an option for those comes later).
- `--folder ID` puts the old My Drive inside a folder of the new account
  (create it first, e.g. "From old account", and pass its ID from the URL).
  Without it, everything lands at the top of the new My Drive.
- Each file is copied server side, as in the M0 spike: it is shared to the
  new account for a moment, copied (Google Docs, Sheets and Slides stay
  native), and the share is removed. A share that cannot be removed is
  remembered and removed at the start of the next run. Each share is
  written to `state.db` before it is made, so even after a crash the next
  run finds and removes it.
- Shortcuts, Google Sites, My Maps and Jamboards cannot be copied by the
  Drive API; they are counted as "not copyable" at the end of the run.
- Copies are new files with new links. Comments, suggestions and version
  history do not come across.
- The first run checks everything. Later runs read Drive's change log since
  the last run:
  - new files and folders are copied;
  - a file edited in the old account is copied again and the previous copy
    moved to the new account's trash, **if** the copy has not been edited in
    the new account. If both were edited, the copy is left alone and the run
    warns about it (decided 2026-12-14);
  - renames and moves are mirrored. Drive cannot tell a rename of a Google
    Doc, Sheet or Slides file from an edit, so renaming one in the old
    account makes a fresh copy (with a new link), like an edit does. Other
    files are just renamed or moved;
  - files deleted or trashed in the old account are **kept** in the new one
    and listed in the report;
  - if you delete a copy in the new account, it stays deleted, even if the
    file changes in the old account later. Folders you delete are made
    again if something new needs to go in them.

## Space check and reports

- `gmigrate check` compares the old account's Gmail and Drive usage with the
  new account's free space, for the accounts Google says are signed in.
  Google does not report Photos separately, so they are counted with Gmail.
  In a Workspace organisation with pooled storage Google reports the whole
  organisation's use, so the Gmail figure is only an upper bound.
- Google Docs, Sheets and Slides use storage once created or edited after
  1 June 2021. Every copy is a new file, so copies of older Docs use space
  in the new account even though the originals did not count.
- The first `sync drive` refuses to start if the Drive data clearly will not
  fit; `--skip-space-check` starts anyway. The first `sync gmail` only warns,
  because its size is an estimate. A first run that was interrupted is not
  checked again. If the new account fills up mid-run, the run stops cleanly
  and says so.
- Every run writes a CSV report to the profile's `reports` folder (the path
  is printed at the end): what was copied, updated, skipped, failed, edited
  in both accounts, or deleted in the old account. It opens in Excel or
  Google Sheets. `gmigrate report` writes the latest run's report again, and
  `gmigrate report 3` run 3's (the run number is in the report's name).

## Where the state lives

`state.db` in the profile folder (`%LOCALAPPDATA%\GMigrate\profiles\<profile>\`)
records every copied item, where each sync got to, and what each run did. It
is not the only record: if it is deleted, the next run checks the new account
for each message's `Message-ID` and each file's or folder's `srcId` app
property, and does not copy those again; it is just slower. One exception:
a Drive file edited in the old account since its last copy gets a fresh
copy if its copy in the new account is unchanged (the old copy goes to the
new account's Trash, so links to it stop working), which is what the next run
would have done anyway. If both were edited, the copy is left alone and the
file is reported as a conflict. The rare message
with no `Message-ID` header can only be matched through `state.db`, so after
losing it such messages are imported again.

The state file belongs to one pair of accounts. A sync refuses to run if
the profile is now signed in to a different old or new account; use a
separate `--profile` for that.

## Signing in again after M0

Mirroring label changes needs the new account's `gmail.modify` permission,
which the M0 build did not ask for. An account signed in with the M0 build
can still do the first full sync. Later runs still copy new mail, but leave
label changes (and the report of mail deleted or trashed in the old account)
until you run `gmigrate signin new` again; the run says how many are
waiting and the next run after signing in applies them.
Signing in again restarts the 8-day token age, so if the M0 token check is
still running, wait until it has passed first.
