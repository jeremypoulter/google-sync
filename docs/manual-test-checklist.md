# Manual test checklist

Tick these off in order. Each stage has a **gate**: do not start the next
stage until the gate passes. The reasoning and the seed items (G01, D06 and
so on) are in [test-plan.md](test-plan.md). Stages marked *M1* or *M2* wait
for that milestone.

Commands are PowerShell. Build from the repository root (Stage 0), then `cd dist`
for every other command. PowerShell does not search the current folder, so where
a command below says `gmigrate` type `.\gmigrate.exe` (or add `dist` to `PATH`). Use
`--profile test` on every command in stages 1 to 7 so test tokens never mix
with real ones.

---

## Stage 0: Prepare (about 2 hours, once)

- [ ] Admin setup done as in [admin-setup.md](admin-setup.md): Cloud project,
      APIs enabled, consent screen External and **In production**, Desktop
      client, client ID **Trusted** in Admin console, Drive external sharing on.
- [ ] Create **TEST-OLD**: a new user in the Workspace domain (Admin console >
      Directory > Users > Add new user), e.g. `gmigrate-test@<domain>`.
- [ ] Create **TEST-NEW**: a fresh personal Google account (and optionally
      **TEST-NEW-2**).
- [ ] Pick an **OUTSIDER** account to send mail and share files from.
- [ ] Seed TEST-OLD Gmail with G01 to G17 (put the ID in each subject).
- [ ] Seed TEST-OLD Drive with D01 to D14 (put the ID in each file name).
- [ ] *(For M2)* Seed Calendar C01 to C08, Contacts P01 to P06, Tasks.
- [ ] Note the starting counts in TEST-OLD: messages per label (Gmail web,
      label list), files in My Drive, events, contacts. Write them in the
      results log.
- [ ] Note, for D01, D02, D06: the sharing list and the last-modified time in the
      old account. Sharing must come out unchanged. Last-modified is expected to
      move forward by a few seconds when a file is copied (the temporary share
      does this), so note it only to confirm no *content* change.
- [ ] Build: `.\scripts\build.ps1 -ClientFile <path>`; run
      `.\dist\gmigrate.exe version` and record it.

**Gate 0:** accounts exist, seed data in place, starting counts recorded.

---

## Stage 1: Sign-in (M0, 20 minutes)

- [ ] `gmigrate signin old --profile test --domain <domain>`; pick TEST-OLD.
  - [ ] "Google hasn't verified this app" appears; *Advanced > Go to GMigrate* works.
  - [ ] It does **not** say "blocked by your organisation".
  - [ ] Consent lists Gmail read, Drive, Calendar read, Contacts read, Tasks read.
  - [ ] Command reports TEST-OLD's address.
- [ ] `gmigrate signin new --profile test`; pick TEST-NEW. Consent lists
      Gmail insert, labels and read, Drive, Calendar, Contacts, Tasks.
- [ ] `gmigrate status --profile test` shows both addresses and checks 1 and 2 passed.
- [ ] Wrong account: `signin old --profile wrong`, pick TEST-NEW. Clear
      "not a Workspace account" error.
- [ ] Wrong account: `signin new --profile wrong`, pick TEST-OLD. Clear
      "is a Workspace account" error.
- [ ] Wrong domain: `signin old --profile wrong --domain example.com`, pick
      TEST-OLD. Clear domain error.
- [ ] Cancel: start `signin new --profile wrong`, click *Cancel* on Google's
      screen. Clear error, command ends.
- [ ] Abandon: start `signin new --profile wrong`, close the browser tab.
      Note what happens (does it wait forever? can Ctrl+C stop it cleanly?).
- [ ] Delete `%LOCALAPPDATA%\GMigrate\profiles\wrong`.

**Gate 1:** both sign-ins work and every wrong path gives a clear message.

---

## Stage 2: Spike copies (M0, 45 minutes)

`--message` needs the Gmail **API** message ID, which is not in the Gmail web
URL or in *Show original*. Get it from the
[API explorer](https://developers.google.com/gmail/api/reference/rest/v1/users.messages/list)
(signed in as TEST-OLD, `userId=me`, `q=subject:G02`), or send yourself the
seed email again so it is the most recent and run without `--message`.

**Gmail**

- [ ] `gmigrate spike gmail --profile test --message <G02 id>`.
  - [ ] Shows "Imported", Message-ID, labels.
  - [ ] In TEST-NEW: sender, date (original, not today), subject, body OK.
  - [ ] All three attachments open and match the originals.
  - [ ] Not in Spam; nobody received a notification.
- [ ] Run the same command again: says "Already in the new account".
- [ ] G07 with `--label-prefix "Old/"`: label appears as `Old/Family/School/2025`, nested.
- [ ] G08: all labels, star and important carried over.
- [ ] G09: unread stays unread, archived stays out of the Inbox.
- [ ] G13: accents, emoji and Chinese characters display correctly.
- [ ] G14: no event created in TEST-NEW's calendar, no reply sent to OUTSIDER.
- [ ] G03 (20 MB attachment) imports; record how long it took.
- [ ] G15 (sent from TEST-OLD to TEST-NEW): record what happens. Expected
      today: "Already in the new account" and the old Sent copy is **not**
      imported (risk R1). Decide whether that is acceptable.

**Drive**

- [ ] `gmigrate spike drive --profile test --file <D01 id>` (ID from the URL).
  - [ ] Shows "Copied ... server side".
  - [ ] In TEST-NEW: a native Google Doc, owned by TEST-NEW. Comments and
        version history are gone (expected; note it).
  - [ ] In TEST-OLD: D01's sharing no longer lists TEST-NEW; content unchanged (last-modified may
        move forward a few seconds, which is expected).
- [ ] Run again: says "Already copied".
- [ ] D02 (Sheet): formulas and chart work.
- [ ] D03 (Slides): images present.
- [ ] D06 PDF and JPEG: copy matches (compare size, or `md5Checksum` via
      [API explorer](https://developers.google.com/drive/api/reference/rest/v3/files/get)
      with `fields=md5Checksum`).
- [ ] D07 (apostrophe and accents in the name): copies, name intact, second
      run detects it.
- [ ] D11 (copy disabled): record whether it falls back to download and
      upload or fails, and that the message is clear.
- [ ] D13 (already shared with TEST-NEW): after the copy, TEST-OLD's sharing
      **still** lists TEST-NEW.
- [ ] A folder ID: clear "is a folder" message.
- [ ] D06 MP4: press Ctrl+C mid-copy. Check D06's sharing in TEST-OLD. If
      TEST-NEW is still listed, run `spike drive` again and confirm it says
      "Removed a leftover temporary share".
- [ ] Run `spike drive` on D01 once more ("Already copied" records check 4 as
      passed again after any cancelled copy above), then
      `gmigrate status --profile test` shows checks 3 and 4 passed.

**Gate 2:** every copy matches, duplicates are detected, no temporary
shares left on source files (shares that existed before, such as D13's, are
kept), no content changed in TEST-OLD (last-modified times may move forward a
few seconds: expected).

---

## Stage 3: Tokens and revoked access (M0, 8+ days elapsed)

- [ ] Day 0: note the date of the Stage 1 sign-ins.
- [ ] Day 1: `gmigrate token-check --profile test` says both work and when to run again.
- [ ] Day 8 or later, without signing in again: `token-check` says
      **Check passed**. If it fails with `invalid_grant`, follow
      [m0-spike.md](m0-spike.md#what-to-look-for) before going further. This
      is the most important M0 result.

Revocation, using a scratch profile each time (`--profile revoke`, signed in
fresh to both accounts), after the 8-day check has passed:

- [ ] Remove GMigrate from TEST-NEW's
      [Third-party connections](https://myaccount.google.com/connections).
      `token-check --profile revoke`: names the new account, says the token was
      rejected, suggests signing in again. `signin new --profile revoke` recovers.
- [ ] Change TEST-OLD's password. Same expectations for the old account.
- [ ] Admin console: set GMigrate from Trusted to Limited (or remove it).
      `token-check --profile revoke` fails clearly for the old account; a new
      `signin old --profile revoke` is
      blocked by the organisation. Set it back to Trusted; sign-in works again
      (may take a few minutes).
- [ ] Suspend TEST-OLD for a moment. Clear error. Unsuspend.
- [ ] Copy the `revoke` profile folder to another Windows user (or PC) and run
      `token-check --profile revoke` there (`status` hides decryption errors and
      just omits the token age): tokens fail to decrypt with a clear error.
- [ ] Edit one byte of `tokens\new.tok`: clear error; `signin new --profile revoke` recovers.
- [ ] Delete the `revoke` profile and remove GMigrate from both accounts'
      Third-party connections.

**Gate 3 (M0 done):** 8-day check passed and every revocation gives a clear,
recoverable message. Record the result in project notes.

---

## Stage 4: Clean Windows machine (M0 now, repeat for M1 GUI)

- [ ] Fresh Windows 11 VM or Windows Sandbox, standard (non-admin) user, no
      developer tools.
- [ ] Download `gmigrate.exe` from an email link or OneDrive into Downloads.
      Record every SmartScreen / Defender warning word for word.
- [ ] Run `.\gmigrate.exe version` and `status`: no missing DLL or runtime errors.
- [ ] Repeat Stage 1 (sign-in) and two spike copies with a new profile.
      - [ ] Works with Edge as default browser.
      - [ ] Works with Chrome as default browser.
      - [ ] No Windows Firewall prompt (record it if one appears).
- [ ] Move the exe to a folder with spaces (`C:\Users\<you>\My Tools\`); still works.
- [ ] Profile is under `%LOCALAPPDATA%\GMigrate\profiles\`.
- [ ] *(M1)* GUI opens on Windows 11 and Windows 10; readable at 150% scaling.
      - [ ] Double-click opens only the window (no console left behind);
            `gmigrate status` from a terminal still prints.
      - [ ] Sign in to both accounts from the window; Cancel while the
            browser waits returns to the step.
      - [ ] Check space, copy Gmail and Drive, press Stop mid-run, copy
            again: it carries on, and "Open report" opens each CSV.
      - [ ] Close the window mid-run: the next start carries on, and the
            run shows as stopped.
      - [ ] Reopening a profile that has synced starts at "Choose".
      - [ ] Light and dark Windows themes are both readable.
- [ ] *(M2)* Scheduled nightly sync runs with the screen locked; log readable.
- [ ] Linux: `gmigrate-linux-amd64 version`, sign-in and one spike on Ubuntu.

**Gate 4:** runs from a download on a clean PC with no extra steps beyond
the documented warnings.

---

## Stage 5: Full copy (M1 for Gmail and Drive, M2 for the rest)

- [ ] Full sync of TEST-OLD into a **fresh** TEST-NEW (or delete everything
      from TEST-NEW first).
- [ ] Gmail: messages per label match the Stage 0 counts, apart from
      documented exclusions (drafts, chats, spam/trash if excluded).
- [ ] Gmail: open 20 random messages in both accounts and compare.
- [ ] Drive: file and folder counts match; folder tree (D08) matches;
      D10 and D14 not copied; no temporary shares left on any source file.
- [ ] Drive: storage used in TEST-NEW is about what TEST-OLD's owned files use.
- [ ] Storage preflight: seed TEST-OLD over TEST-NEW's free space (or fill
      TEST-NEW first). The tool warns before starting, not halfway.
- [ ] *(M2)* Calendar C01 to C08 compared field by field; next 12 weeks of
      C02/C03 match instance by instance; OUTSIDER received **no** emails.
- [ ] *(M2)* Contacts P01 to P06 compared; groups correct.
- [ ] *(M2)* Tasks lists, due dates, subtasks, completed state.
- [ ] *(M2)* D09 sharing recreated from TEST-NEW; OUTSIDER got only the
      expected notification (or none, as designed).
- [ ] TEST-OLD unchanged: D01/D02/D06 modified times and sharing as recorded
      in Stage 0.

**Gate 5:** counts match, samples match, outsiders were not emailed, source unchanged.

---

## Stage 6: Incremental sync (M1/M2)

- [ ] Run sync again with no changes: **zero** items copied, finishes quickly.
- [ ] Make these changes in TEST-OLD, then sync:
  - [ ] New email from OUTSIDER: copied once.
  - [ ] Label added to an old email; label removed from another: as designed.
  - [ ] Email deleted: still present in TEST-NEW; reported.
  - [ ] New Drive file: copied once.
  - [ ] D02 edited in TEST-OLD only: TEST-NEW copy updated (old copy in the trash).
        **Sync and verify this before the next item.**
  - [ ] Then edit D02 in **both** accounts and sync again: a warning is shown, the
        TEST-NEW content is left exactly as edited, nothing is overwritten.
  - [ ] Edit a Google Doc in TEST-OLD **while** `sync drive` is copying it (a
        large Doc, or start typing right as it starts). The next sync copies
        it again and TEST-NEW ends with the latest text. Repeat with two quick
        edits a few seconds apart after the first sync (these may merge into
        one revision): the next sync still copies the Doc again.
  - [ ] A file renamed and another moved to a different folder: mirrored.
  - [ ] A file deleted: still present in TEST-NEW; reported.
  - [ ] *(M2)* New event, edited event, one instance of C02 cancelled: mirrored.
  - [ ] *(M2)* New contact, edited contact: mirrored.
- [ ] Delete a copied file in TEST-NEW, sync: behaves as designed (re-copy or skip).
- [ ] Delete the profile's local state (SQLite file), sync: **nothing**
      copied twice (mapping rebuilt from source IDs in TEST-NEW).
- [ ] Repeat a no-change sync a few days later: still zero copied.
- [ ] Counts still match Stage 0 counts plus the additions.

**Gate 6:** no duplicates anywhere after every change.

---

## Stage 7: Interruption, resume, rate limits (M1)

- [ ] Kill the process in Task Manager during Gmail copy; restart; resumes,
      no duplicates.
- [ ] Same during Drive copy; also check no temporary shares are left after
      the restarted run.
- [ ] Turn off Wi-Fi mid-run for 2 minutes, then back on: retries and
      continues (or stops clearly and resumes on restart).
- [ ] Sleep the laptop mid-run, wake it: same.
- [ ] Bulk seed TEST-OLD (thousands of emails, hundreds of files) and run:
      the tool shows it is being rate limited and waiting, and completes.
- [ ] Make the profile folder read-only, run: clear error, nothing corrupted;
      restore permissions and run: continues.

**Gate 7:** every interruption recovers by running the tool again.

---

## Stage 8: First real account (dry run)

- [ ] Pick the family member with the smallest, least critical account.
- [ ] Admin console: check their Gmail and Drive sizes fit in 15 GB (or that
      they have bought more storage).
- [ ] Their new personal account exists and they can sign in to it.
- [ ] On **their** PC, with them present, run the tool with their own profile
      name (not `test`).
- [ ] Check together: their 10 most important emails, folders, documents,
      events and contacts are in the new account.
- [ ] Gmail and Drive counts match (as in Stage 5).
- [ ] Workspace account left exactly as it is: no forwarding change, no
      suspension, no licence change.
- [ ] They use both accounts for a week and keep a list of anything missing.
- [ ] Incremental syncs during the week: no duplicates.
- [ ] Every item on their list is fixed or explained.

**Gate 8:** the first person signs off.

---

## Stage 9: Remaining accounts and cutover

- [ ] Repeat Stage 8 for each person, largest account last.
- [ ] Final sync for everyone on the same day.
- [ ] *(M4)* Cutover checklist done for each person (passwords, "Sign in with
      Google" sites, filters, signatures, YouTube, phone accounts).
- [ ] Suspend (not delete) the Workspace accounts. Wait at least 2 to 4 weeks.
- [ ] Delete TEST-OLD and remove GMigrate from Trusted apps when finished.
- [ ] Only then delete the Workspace accounts and cancel the subscription.

---

## Results log

Copy a row per test run.

| Date | Build | Stage / item | Pass / Fail | Notes |
|------|-------|--------------|-------------|-------|
| 2026-12-13 | dev (c8098e9, Linux, frenzy) | 1: signin old | Pass | test@bigjungle.net. App in Testing with test users (Publish app greyed out), so "unverified app" screen shown. First try before test users were added: "Access blocked: has not completed verification" (403 access_denied). |
| 2026-12-13 | dev | 1: sign-in left waiting | Fail | After the 10 min timeout the only message is `waiting for sign-in: context deadline exceeded`, which is not a clear error. |
| 2026-12-13 | dev | 1: signin new | Pass | synctest348@gmail.com |
| 2026-12-13 | dev | 1: status | Pass | Both addresses shown, checks 1 and 2 passed. |
| 2026-12-13 | dev | 2: spike gmail (latest message) | Pass | Imported a Google notification in 3.1 s, labels INBOX/UNREAD/CATEGORY_UPDATES. Rerun: "Already in the new account". |
| 2026-12-13 | dev | 2: spike drive (D01) | Pass | "D01 test doc" copied server side in 4.7 s. Rerun: "Already copied". Before the doc existed: clear "no Google Docs owned by the old account; pass --file". |
| 2026-12-13 | dev | 3: token-check day 0 | Pass | Both refresh OK. Day-8 run due after Mon 21 Dec 16:30; will fail with invalid_grant while the app is still in Testing (7-day token limit). |
| 2026-12-13 | dev | 2: D01 sharing after copy | Pass | TEST-OLD's D01 no longer shared with synctest348@ (temporary share removed). |
| 2026-12-14 | dev | 3: re-sign-in after publishing | Pass | App now In production (privacy/terms from PR 3, no logo). Both accounts signed in again, unverified-app screen shown and passable. 8-day token-check due Tue 22 Dec about 10:30. |
| 2026-12-14 | dev | 1: wrong account, old side picks @gmail.com | Pass | "synctest348@gmail.com is not a Workspace account ... Nothing was saved". |
| 2026-12-14 | dev | 1: wrong account, new side picks Workspace | Pass | "test@bigjungle.net is a Workspace account (bigjungle.net) ... Nothing was saved". |
| 2026-12-14 | dev | 1: wrong domain | Pass | "test@bigjungle.net is on bigjungle.net, expected an account on example.com". |
| 2026-12-14 | dev | 1: cancel on consent screen | Pass | Command ends at once with "access was denied. If Google said the app is blocked by your organisation, ask the Workspace admin to mark the client ID as Trusted ...; otherwise make sure every permission box was ticked". Clear. (Earlier "Back to safety" on the unverified-app screen sends nothing back, so the command just waited.) |
| 2026-12-14 | dev | 1: abandon (close tab) | Fail (note) | The command waits the full 10 min, then ends with only "waiting for sign-in: context deadline exceeded". Ctrl+C stops it cleanly ("context canceled"). Suggest a clearer timeout message and a --timeout flag. |
| 2026-12-14 | dev + claude/m0-fixes | 2: copy changes the source's last-modified time | Finding | Share + unshare move the old file's modifiedTime forward a few seconds each time, so Stage 2's "last-modified unchanged" cannot hold for share-then-copy. Sharing itself is restored. |
| 2026-12-14 | claude/m0-fixes | 2/6: source edited, copy untouched | Pass | First run "Updated" (new copy, old moved to trash), second run "Already copied". Needed a fix: the source's modifiedTime was re-recorded after unsharing, otherwise every run looked like an edit. |
| 2026-12-14 | claude/m0-fixes | 2/6: source and copy both edited | Pass | "Not copied again" plus WARNING; copy left as edited, on repeated runs. |
| | | | | |
