package serve

import (
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// Extended DevMap query kinds aliased to DevCouncil's dc/devmap.QueryKind
// constants. All 14 query kinds now execute through dc/devmap.Client.Advanced
// (using the warm MCP session when enabled, with bounded CLI fallback).
const (
	QueryBlast     = mapclient.QueryBlast
	QuerySuspects  = mapclient.QuerySuspects
	QuerySkeleton  = mapclient.QuerySkeleton
	QueryLiterals  = mapclient.QueryLiterals
	QueryDocDrift  = mapclient.QueryDocDrift
	QueryRoutes    = mapclient.QueryRoutes
	QueryAPIImpact = mapclient.QueryAPIImpact
	QueryCypher    = mapclient.QueryCypher
	QueryPreview   = mapclient.QueryPreview
)
