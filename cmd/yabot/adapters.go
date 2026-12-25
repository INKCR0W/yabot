package main

import "github.com/a0love/yabot/internal/tenant/contract"

// latePurger breaks the construction cycle between chats, which needs the features as purgers,
// and the features, which need chats. The purger is set before anything starts.
type latePurger struct{ contract.ChatPurger }
