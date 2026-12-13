# GMigrate privacy policy

*Last updated: 13 December 2026*

GMigrate is a small desktop tool written for one family. It copies a person's
own data from their old Google Workspace account to their own personal Google
account. It is not a service: there is no GMigrate server, and the developer
never receives your data.

## What GMigrate accesses

When you sign in, Google asks you to allow GMigrate to:

| Account | Access | Why |
|---------|--------|-----|
| Old (Workspace) account | Read Gmail, Calendar, Contacts, Tasks | To read what needs copying |
| Old (Workspace) account | Full Drive access | To share each file with your new account for a moment so it can be copied, then remove that share |
| New (personal) account | Add email, manage labels, read Gmail | To import email and check what has already been copied, so nothing is copied twice |
| New (personal) account | Drive, Calendar, Contacts, Tasks | To create the copies |
| Both | Your email address and basic profile | To check you picked the right account |

GMigrate only uses this access to copy your data from one of your accounts to
the other, when you run it. It does not read, analyse or use your data for any
other purpose.

## Where your data goes

- Your data moves **directly between Google's servers and your computer**, or
  between your two Google accounts inside Google. It is never sent to the
  developer or to any third party.
- GMigrate stores, **on your own computer only**, the sign-in tokens for your
  two accounts and a small record of what has been copied (IDs, dates and
  checks, not the content of your email or files). On Windows the tokens are
  encrypted for your Windows user account.
- GMigrate has no analytics, tracking, advertising or crash reporting.

## Google API Services User Data Policy

GMigrate's use and transfer of information received from Google APIs adheres
to the [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy),
including the Limited Use requirements. Data from Google APIs is not used for
advertising, is not sold, is not transferred to anyone else, and is not read
by any person, except by you.

## Removing access and data

- Remove GMigrate's access at any time from each account's
  [Third-party connections](https://myaccount.google.com/connections) page.
- Delete GMigrate's local data by deleting its profile folder:
  `%LOCALAPPDATA%\GMigrate` on Windows, `~/.local/share/gmigrate` on Linux.
- Copies made in your new account are yours, and stay there until you delete them.

## Contact

Questions: open an issue at <https://github.com/jeremypoulter/google-sync/issues>.
