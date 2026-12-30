// Package docs holds the hand-written part of the documents the service
// serves from its binary.
package docs

import _ "embed"

// LLMsIntro is the opening of /docs/llms.txt, the one page an agent
// reads in one go, inside a turn or outside with a key: the nouns, how to start
// and follow work, and the rules. The routes table that ends the page is not here: package api
// generates it from its route list (api/guide.go), so the page cannot name a
// route that does not exist or leave one out.
//
//go:embed llms-intro.txt
var LLMsIntro []byte
