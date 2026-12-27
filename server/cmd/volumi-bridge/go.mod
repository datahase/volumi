module volumi.local/bridge

go 1.26.0

require (
	golang.org/x/net v0.65.0
	volumi.local/server v0.0.0
)

replace volumi.local/server => ../..
