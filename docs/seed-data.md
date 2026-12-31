# Seed data for the test account

`gmigrate seed-test` fills a **test** old account with a fixed set of emails
and Drive files, so a sync can be checked against data that is known in
advance. The IDs (G01, D06 and so on) are the ones in
[test-plan.md](test-plan.md).

## Running it

Sign in to both test accounts first (`signin old`, `signin new`), then:

```powershell
.\gmigrate.exe seed-test --account test@your-domain
```

Add `--profile` if the test accounts are not in the default profile.

- **It asks for one extra sign-in.** The normal old-account sign-in can only
  read mail, and stays that way. Adding emails needs two more permissions, so
  the command opens the browser once: pick the test account and tick every
  box. That sign-in is used for this run only and is not saved. It does not
  replace the saved one or restart its 8-day token age. Do not remove GMigrate
  from the account's Third-party connections afterwards, because that ends the
  saved sign-in too.
- **It only touches the account you name.** `--account` must match the
  profile's old account, so a family member's account cannot be filled by
  accident. The new account is not changed, but file D13 is shared with it, so
  the command first checks which account the saved new sign-in really reaches.
- **Nothing is sent.** Emails are put straight into the mailbox, and the other
  person in them is `outsider@example.com`, an address that cannot exist.
- **Running it again adds only what is missing.** That also covers a run that
  was stopped or had failures. Emails you moved to the Trash still count as
  there, so empty the Trash first to start afresh. Files in the trash do not
  count as there, except D14.
- `--only gmail` or `--only drive` seeds just one. `--only drive` needs no
  extra sign-in. `--no-browser` prints the sign-in link instead of opening it.

It uploads about 130 MB. Each line of the output gives the item's ID, its
Google ID (what `spike gmail --message` and `spike drive --file` take) and its
name.

## What a first sync should do

These are the totals for the seed data alone. Anything else already in the
test account is added on top.

| Command | Expected |
|---------|----------|
| `sync gmail` | 20 copied, 0 failed |
| `sync gmail --include-spam-trash` | 22 copied, 0 failed |
| `sync drive` | 16 files and folders: 5 folders made, 10 copied, 1 not copyable (D12), 0 failed |
| Either one, run again | 0 copied |

## Emails

22 emails in 18 threads. "Received" is from `outsider@example.com` to the test
account; "sent" is the other way round. Unless the table says "unread", the
email is read. Times are UTC.

| ID | Subject | Date | Labels | What is in it |
|----|---------|------|--------|---------------|
| G01 | G01 Plain text | 2025-03-01 09:30 | INBOX | Received, text only |
| G02 | G02 Three attachments | 2025-03-02 09:30 | INBOX | `G02 document.pdf`, `G02 photo.jpg`, `G02 letter.docx` |
| G03 | G03 20 MB attachment | 2025-03-03 09:30 | INBOX | `G03 large.bin` |
| G05-1 to G05-5 | G05 Thread of five (replies start with "Re:") | 2025-03-05, hourly from 10:30 | 1, 3, 5: INBOX; 2, 4: SENT | One thread; 1, 3, 5 received and 2, 4 sent |
| G06 | G06 Sent mail | 2025-03-06 09:30 | SENT | Sent |
| G07 | G07 Nested label | 2025-03-07 09:30 | INBOX, `Family/School/2025` | |
| G08 | G08 Three labels, starred, important | 2025-03-08 09:30 | INBOX, STARRED, IMPORTANT, `Receipts`, `Travel`, `To do` | |
| G09-unread | G09 Unread in the Inbox | 2025-03-09 09:30 | INBOX, UNREAD | The only unread one |
| G09-archived | G09 Read and archived | 2025-03-09 10:30 | none | |
| G10-social | G10 Social tab | 2025-03-10 09:30 | INBOX, CATEGORY_SOCIAL | |
| G10-promotions | G10 Promotions tab | 2025-03-10 09:30 | INBOX, CATEGORY_PROMOTIONS | |
| G10-updates | G10 Updates tab | 2025-03-10 09:30 | INBOX, CATEGORY_UPDATES | |
| G10-forums | G10 Forums tab | 2025-03-10 09:30 | INBOX, CATEGORY_FORUMS | |
| G11-spam | G11 In Spam | 2025-03-11 09:30 | SPAM | Copied only with `--include-spam-trash` |
| G11-trash | G11 In Trash | 2025-03-11 09:30 | TRASH | Copied only with `--include-spam-trash` |
| G13 | G13 Café, naïve, 🎉, 你好 | 2025-03-13 09:30 | INBOX | Accents, emoji and Chinese in the body too |
| G14 | G14 Calendar invitation | 2025-03-14 09:30 | INBOX | Invitation for 2025-03-20 14:00. The sync must not add it to the new account's calendar |
| G16 | G16 Very old | 2004-04-01 12:00 | INBOX | |

The `Message-ID` of each is `<gmigrate-seed-ID@example.com>`, for example
`<gmigrate-seed-G05-2@example.com>`. Search Gmail for
`rfc822msgid:gmigrate-seed-G05-2@example.com` to find one.

`seed-test` also makes the labels `Family` and `Family/School`, as the Gmail
website would. No email carries them, and the sync only makes labels that an
email carries, so they are **not** in the new account.

## Drive files

Everything is inside the folder `GMigrate seed`.

| ID | Path under `GMigrate seed/` | Type | After the sync |
|----|------------------------------|------|----------------|
| D01 | `D01 Google Doc` | Google Doc: a heading and two short paragraphs | Copied, still a Google Doc |
| D02 | `D02 Google Sheet` | Google Sheet: 10, 20 and 30, with `=SUM(B2:B4)` in B5 | Copied; B5 is still a formula and shows 60 |
| D06-pdf | `D06 document.pdf` | PDF | Copied, same checksum |
| D06-jpeg | `D06 photo.jpg` | JPEG, 640 x 480 | Copied, same checksum |
| D06-large | `D06 large.bin` | 100 MB of noise | Copied, same checksum |
| D07 | `D07 Mum's récipes.docx` | Word document | Copied, name intact |
| D08-1, D08-1-file | `D08 Level 1/D08 one.txt` | Folder and text file | Copied, same place |
| D08-2, D08-2-file | `D08 Level 1/D08 Level 2/D08 two.txt` | Folder and text file | Copied, same place |
| D08-3, D08-3-file | `D08 Level 1/D08 Level 2/D08 Level 3/D08 three.txt` | Folder and text file | Copied, same place |
| D08-empty | `D08 Empty folder` | Folder | Made, empty |
| D12 | `D12 Shortcut to D01` | Shortcut | Not copied; reported as not copyable |
| D13 | `D13 shared.txt` | Text, already shared with the new account | Copied, and the old file is **still** shared with the new account |
| D14 | `D14 trashed.txt` | Text, in the trash | Not copied |

Each file has its ID in `appProperties.seedId`, which GMigrate can search for.

## Sizes and checksums

The bytes are the same on every run. A copy's `md5Checksum` in Drive, or the
MD5 of a downloaded attachment (`Get-FileHash -Algorithm MD5`), must match.

| File | Bytes | MD5 |
|------|-------|-----|
| `G02 document.pdf`, `D06 document.pdf` | 592 | `60b8ffbfc2ee2d12ecb947c2cae48b66` |
| `G02 photo.jpg`, `D06 photo.jpg` | 11,929 | `b0f431e4d95181b780e2396812b21cf4` |
| `G02 letter.docx`, `D07 Mum's récipes.docx` | 1,310 | `537e64277f1d69709c81076b1b1975f2` |
| `G03 large.bin` | 20,971,520 | `56fb766ca7a5cf4681901e1b977a5f02` |
| `D06 large.bin` | 104,857,600 | `814acd9668fb471310cedb23b8f5546c` |
| `D08 one.txt` | 16 | `ecea75859ef6829a2b2ab65e7ec24585` |
| `D08 two.txt` | 16 | `979f8f411cfedcb0c71ed702f133924f` |
| `D08 three.txt` | 16 | `864f732d406939095a4c2b9c79f881d4` |
| `D13 shared.txt` | 44 | `872c1d1cb84df197a5413092f6857c28` |
| `D14 trashed.txt` | 13 | `1814b64cd736e802a444eb653c4fa9d3` |

## Still to add by hand

These need another real account, a Google editor, or a permission this
command does not ask for: G04, G12, G15, G17, G18, D03, D04, D05, D09, D10,
D11 and D15, and all of the Calendar, Contacts and Tasks items.

These items are seeded, but the test plan also wants something added to them:

- **D01:** comments, suggestions and a longer revision history.
- **D02:** a chart, and a formula that refers to a second sheet.
- **D06:** an MP4 of 100 MB or more, and a ZIP.

## Changing the data

The items are defined in `internal/seed/data.go`. A test checks that every
name, label and checksum there also appears in this file, and another runs a
full sync of the seed data against fake Google servers and checks the totals
above.
