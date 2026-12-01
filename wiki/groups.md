# Workspaces from Microsoft groups

salt.md can take who belongs in which workspace from the groups in your
Microsoft directory (Entra ID). You map a group to a workspace and a role, and
from then on joining the group in Microsoft puts a person into the workspace,
leaving it takes them out again, and blocking their Microsoft account switches
off their account here. This page is for the instance owner who sets it up: what
Microsoft needs, what you enter in salt.md, how people are matched, and exactly
which changes the sync makes and which it never makes.

It works with Microsoft only. Google sign-in and passwords are untouched by it.

## What it does

The groups give people their basic set of workspaces. Your own decisions sit on
top of that and always win.

1. **Being in a mapped group gives its workspace, with the mapped role.** When
   several groups give the same workspace, the highest role counts (admin, then
   member, then viewer).
2. **What a person set by hand is never touched.** A role somebody changed, a
   workspace somebody gave, a workspace somebody took away: the sync leaves all
   of it as it is, on every run.
3. **Leaving a group takes away only what a group gave** and nobody changed since.
4. **A blocked or deleted Microsoft account switches the account here off**, the
   same way **Deactivate account** in **Manage users** does.
5. **New accounts come from the first Microsoft sign-in**, and only for members
   of a mapped group.

Everything that existed before you switched the sync on counts as set by hand.
The first run therefore takes no workspace away from anybody. It does switch
off accounts the directory already blocks.

**The instance owner is outside all of it.** The sync never gives the owner a
workspace, never takes one away and never switches the owner's account off. The
owner already reaches every workspace through emergency access, which is logged;
a group mapping is not meant to be a quieter way in.
([Permissions](permissions.md))

Workspaces that no group is mapped to are not touched at all, and neither is
anybody whose address the directory does not know, such as a guest from another
company who signs in with a password.

## What it needs at Microsoft

The sync has to work while nobody is signed in: a person who leaves a group
usually does not sign in again, and that is exactly when their access has to
end. So it reads the directory as an app of its own, not through anybody's
sign-in.

In the Microsoft Entra admin center:

1. **App registrations → New registration.** Supported account types: accounts
   in this organizational directory only. No redirect URI.
2. **API permissions → Add a permission → Microsoft Graph → Application
   permissions**: `GroupMember.Read.All` and `User.Read.All`.
3. **Grant admin consent** for your organisation.
4. **Certificates & secrets → New client secret**, and keep the value.

Both permissions only read. `GroupMember.Read.All` lists who is in a group,
nested groups included. `User.Read.All` is needed for one property: whether an
account is blocked. That is not among the basic properties the smaller
`User.ReadBasic.All` covers, and without it the sync cannot tell a blocked
person from an active one, so it refuses to run rather than guess.

Not needed: a groups claim in the token, any token configuration, assigning
groups to the app (which would require Entra ID P1), or a redirect URI.

**Why an app of its own.** You can leave the app fields empty, and the sync then
uses the app behind **Sign in with Microsoft**. That app is often open to every
organisation and usually also carries the permission to send mail. With the
directory permissions on it as well, whoever learns that one secret can read
your whole directory. Kept apart, a leaked sign-in secret reads nothing.

The **group object ID** is on the group's overview page in the Entra admin
center, labelled *Object ID*. A Microsoft 365 group behind a team in Teams works
the same as a security group.

## What you enter in salt.md

![The Groups tab: directory groups mapped to workspaces and roles, and the run buttons.](img/admin-groups.png)

Account menu (your avatar) → **Instance settings** → the **Groups** tab. The
tab is only there for the instance owner; the server refuses everybody else,
and refuses API tokens even when they belong to the owner.

- **Keep workspaces in step with the groups**: the switch. Off by default.
- **Directory**, a card with three fields:
  - **Directory (tenant) ID**: the ID, not a domain. Empty uses the tenant of
    the Microsoft sign-in, when that is an ID ([One organisation
    only](sso.md#one-organisation-only)).
  - **Client ID (application ID)** and **Client secret** of the app above. A
    stored secret shows as *•••••• (stored)* and is never sent back. Empty uses
    the sign-in app.
- **Group, workspace, role**: one line per mapping, with **Add a mapping** to
  add one. The workspace list offers every workspace except personal ones,
  which only their owner hands out. The role list offers every role a workspace
  knows. One workspace may have several groups; one group may give several
  workspaces.

Once a run has read a group, its Microsoft name appears under the ID.

**Save** at the bottom of the dialog stores the tab together with the others.
The server checks it first and stores nothing that is wrong:

| Message | Cause |
| --- | --- |
| *A group must be given as its object ID (a GUID).* | a group name, or a typo, in the ID field |
| *A personal space cannot be given out by a group.* | not offered in the list, so only reachable over the API |
| *The directory must be given as its ID (a GUID), not as a domain.* | `contoso.onmicrosoft.com` instead of the ID |
| *Unknown role.* | over the API only |
| *The sync needs the directory ID, an app with its secret and at least one mapping.* | the switch was turned on before those exist; the mappings are stored and the switch stays off |

## Checking and running

Two buttons under **Run**:

- **Check now** reads the directory and lists what would change: who joins which
  workspace with which role, who leaves, whose role changes, which accounts
  would be switched off or on, and which accounts would be linked. It changes
  nothing and works while the switch is off, so the first look comes before the
  first change.
- **Sync now** makes those changes. It only works while the switch is on, and
  it goes past the safety stop below: you have seen the list and pressed the
  button.

Both save the tab first when it has unsaved changes, so the list you see is the
list that runs.

While the switch is on, the sync also runs on its own: a minute after the server
starts, every 15 minutes after that, at once when you switch it on, and for one
person whenever that person signs in with Microsoft. **Last run** shows when it
last ran and what it did, or why it failed.

## How people are matched

Every Microsoft sign-in records which directory account it was: the directory's
ID and the account's ID in it. The sync matches a group member by that ID
first. A person whose address is renamed in the directory therefore keeps the
same account here.

An account that has never signed in with Microsoft since is matched once by its
**confirmed** address, against the account's user principal name or mail, and
linked from then on. That is the same trust the sign-in has always placed in a
confirmed address. An address that was changed in **Profile** and never
confirmed is not matched. ([Your account](account.md))

The sync also looks up accounts that no mapped group mentions, so it notices a
person who left the company and is in no group any more. It only does that for
addresses at a domain the directory itself uses, so an outside account at
another company's domain is never looked up, and it asks again about an address
the directory did not know at most once a day.

## Hand goes first

| What a person does | What the sync does afterwards |
| --- | --- |
| changes the role of somebody a group put in a workspace | keeps that role on every run, also after the person leaves the group |
| adds somebody to a workspace by hand, invites them, or gives them access in **Manage users** | keeps that membership on every run, also after the person leaves the group |
| removes somebody a group gives the workspace to | does not give it back while the group still gives it |
| hands a workspace on when an account is deleted, or adopts an ownerless one | keeps it: that admin is in charge now |

A membership the sync gave carries a small **from a group** label in the
workspace's member list. Changing it there makes it yours.

**Taken away by hand** lists the workspaces somebody removed although a group
would give them. **Hand back to the group** next to a line ends that: the next
run gives the workspace again if the group still does. Leaving the group ends it
as well. Joining again later counts as a new decision of the group, and the
workspace comes back.

## Blocked and deleted accounts

When the directory reports an account as blocked, or no longer knows it, the
sync deactivates the account here: sessions, API tokens, signed-in connections
and the calendar link end at once, and an open editor stops writing. What the
groups gave goes with it; what was set by hand stays, on an account that can no
longer sign in.

The sync acts on the **change** in the directory, not on its state:

- An account it switched off comes back on when the directory unblocks it, at
  the next run or as soon as the person signs in with Microsoft again.
- An account a person switched off stays off, whatever the directory says.
- An account a person switches back on while the directory still blocks it
  stays on. The sync acts again only when the directory changes again.

A newcomer who is given a former colleague's address cannot switch on the old
account by signing in: that needs the directory account it was linked to.

## New accounts

While the switch is on, the groups decide who gets an account, in place of the
registration policy, for every Microsoft sign-in from the sync's directory. A
member of at least one mapped group gets an account at the first sign-in and
lands straight in the workspaces their groups give. Anybody else gets none, even
under **Open (anyone)**. Sign-ins from other organisations, Google and
passwords follow the registration policy as before. ([Single sign-on](sso.md))

| Message on the sign-in screen | What happened |
| --- | --- |
| *Your Microsoft account is in none of the groups that have access here. Ask your administrator.* | no account here, and in no mapped group |
| *Your group memberships could not be checked, so no account was created. Please try again later.* | no account here, and the directory could not be asked; Microsoft's own words follow in brackets |
| *This account has been deactivated. Talk to an admin.* | the account exists and is switched off |

A person who already has an account signs in even when the directory cannot be
asked; their workspaces then catch up at the next run.

## The safety stop

A run that would take access away from **more than three people and more than a
quarter of everybody the sync looks after** at once does not apply on its own.
It changes nothing, writes *held back a run* into the activity log, and **Last
run** says how many people it would have affected. Look at **Check now**, and
press **Sync now** when the list is right.

That is what protects you from a mapping to the wrong group, a group emptied by
mistake, or a directory that suddenly answers with nobody. A run that fails
halfway changes nothing at all: a member list that broke off would read exactly
like a list of people who left.

## What the log shows

Every change the sync makes appears in the activity log with the badge
*automatic* and the name **Group sync**: who, which workspace, which role and
which groups. ([History and audit](history-and-audit.md))

| Wording in the log | What happened |
| --- | --- |
| gave a workspace: | a group put somebody into a workspace |
| changed a role: | the role a group gives changed |
| took a workspace away: | nobody's group gives it any more, and nobody had changed it by hand |
| deactivated the account: / reactivated the account: | blocked, deleted or unblocked in the directory |
| created an account: | a first sign-in by a member of a mapped group |
| linked an account: | an account was matched to its directory account by its address |
| held back a run: | the safety stop |
| changed the group sync: | the owner saved the tab |
| handed back to the group: | the owner pressed **Hand back to the group** |

Entries about a workspace are visible to its members, like every other entry
there.

## When something goes wrong

| **Last run** says | What actually happened |
| --- | --- |
| *Microsoft did not accept the app for the group sync. Check the directory ID, the app ID and the secret.* | a wrong or expired secret, a wrong app ID, or a directory the app does not belong to |
| *Microsoft refused: the app lacks the permissions GroupMember.Read.All and User.Read.All, or the admin consent for them.* | the permissions are missing, or consent was never granted |
| *A mapped group does not exist in the directory.* | a mistyped or deleted group ID |
| *The group sync failed. Nothing was changed.* | anything else: Microsoft unreachable, a timeout. The cause follows in brackets |

**A client secret expires.** Microsoft gives them a lifetime of up to two years.
When it runs out, every run fails with the first message, and nothing changes
until you enter a new one. If the sync uses the sign-in app, Microsoft sign-in
stops on the same day.

## Turning it off

Untick **Keep workspaces in step with the groups** and save. Nothing is removed:
the memberships the groups gave stay, now simply memberships, and the next
Microsoft sign-in follows the registration policy again. Switched back on, the
sync picks up where it left off.

## Over the API

The tab uses four routes, all for the owner's browser session only:
`/api/admin/group-sync` (read and save), `/api/admin/group-sync/run` (check or
run) and `/api/admin/group-sync/revoked/{workspaceId}/{userId}` (hand back to
the group). ([The REST API](api.md))

## Related

- [Single sign-on](sso.md): the Microsoft sign-in this builds on
- [Administration](administration.md): the other tabs, and **Manage users**
- [Workspaces](workspaces.md): members and roles
- [Permissions](permissions.md): what a role allows
- [History and audit](history-and-audit.md): the activity log
