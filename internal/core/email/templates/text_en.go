package templates

var english = Texts{
	Language: "en",

	Tagline:  "product analytics",
	LinkHint: "Trouble with the button? Paste this link into your browser:",

	SignInSubject:     "Your sign-in link",
	SignInPreview:     "Your single-use sign-in link for {product}",
	SignInHeading:     "Sign in to {product}",
	SignInBody:        "Use the button below to sign in. The link works once and expires shortly.",
	SignInButton:      "Sign in to {product}",
	SignInFooter:      "You received this because a sign-in was requested for this address. If that wasn't you, you can ignore this email.",
	SignInPlainBody:   "Use the link below to sign in. It works once and expires shortly.",
	SignInPlainFooter: "If you didn't request this, you can ignore this email.",

	InviteSubject:     "{inviter} invited you to join {org}",
	InvitePreview:     "{inviter} invited you to join {org}",
	InviteHeading:     "Join {org} on {product}",
	InviteBody:        "{inviter} invited you to join {org} on {product}. Accept the invitation to get started.",
	InviteButton:      "Accept invitation",
	InviteFooter:      "This invitation expires in 7 days. If you weren't expecting it, you can ignore this email.",
	InvitePlainBody:   "{inviter} invited you to join {org} on {product}.",
	InvitePlainLink:   "Accept the invitation using the link below:",
	InvitePlainFooter: "This invitation expires in 7 days.",

	UnnamedInviteSubject:   "Invitation to join {org}",
	UnnamedInvitePreview:   "You've been invited to join {org} on {product}",
	UnnamedInviteBody:      "You've been invited to join {org} on {product}. Accept the invitation to get started.",
	UnnamedInvitePlainBody: "You've been invited to join {org} on {product}.",
}
