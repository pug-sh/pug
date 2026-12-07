# App verification

An org admin creates a claim through the dashboard AppVerificationService with
the project's `x-project-id`. The service accepts a Google Play package name or
listing URL, or a numeric App Store ID or listing URL. A draft expires in seven
days. Only a successful store check reserves an app, and each store app can have
one verified project. The admin can list claims, view their invitation
instructions, and revoke them.

## Operator workflow

Run the commands against the same PostgreSQL writer as the server. Each command
takes a project ID and a claim ID, and records the `--actor` supplied by the
operator who performed it.

1. Provision a verifier dedicated to the claim. For Google, create a fresh
   service account, enable the Play Developer Reporting API in its Cloud project,
   and record its email and numeric unique ID from Google Cloud. For Apple, use a
   dedicated new Apple Account and its primary email as the recipient. The
   operator must verify this is a new account, since its primary email and
   individual API key can both be changed. Run
   `pug apps assign <project-id> <claim-id> --verifier-email <email> --actor <actor>`.
   For Google, add `--google-account-id <account-id>`.
2. Ask a store admin to grant the verifier access limited to the target app.
   In Play Console, grant **View app information (read-only)**. In App Store
   Connect, use an app-limited role confirmed during provider preflight. The
   Account Holder may need to enable API access. Resend an expired Apple
   invitation while the Pug claim is still active. [Play permissions](https://support.google.com/googleplay/android-developer/answer/9844686) · [App Store Connect invitations](https://developer.apple.com/help/app-store-connect/manage-your-team/add-and-edit-users/) · [Apple API access](https://developer.apple.com/help/app-store-connect/get-started/app-store-connect-api/)
3. For Apple, accept the invite as the assigned account, generate an individual
   API key in that account's profile, and record its ID with
   `pug apps bind-apple-key <project-id> <claim-id> --key-id <key-id> --actor <actor>`.
4. Run `pug apps verify <project-id> <claim-id> --credential-file <file> --actor <actor>`.
   Provide the Google service-account JSON or the Apple individual `.p8` from
   protected operator storage. Use `--credential-file -` to read from stdin.
   If store access has yet to propagate, retry with the same verifier.
5. After verifying or abandoning a claim, retire its credential and ask the
   store admin to remove the grant. A completed binding remains active. An admin
   can revoke it in Pug, or an operator can run
   `pug apps revoke <project-id> <claim-id> --actor <actor>`. Project deletion
   also releases the binding. A transfer requires a fresh claim and store grant
   for the receiving project.

Before running a store for customers, complete this workflow on a controlled
app. Verify the app-scoped grant gives access to the intended app, a different
app is refused, and removing the grant removes provider access. Start with
Google Play. Confirm Apple's role can authorize both the exact app read and
individual key generation before using Apple with customers. [Play Developer Reporting apps.search](https://developers.google.com/play/developer/reporting/reference/rest/v1beta1/apps/search) · [Apple individual API tokens](https://developer.apple.com/documentation/appstoreconnectapi/generating-tokens-for-api-requests) · [App Store Connect app read](https://developer.apple.com/documentation/appstoreconnectapi/get-v1-apps-_id_)
