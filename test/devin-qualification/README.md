# Devin gateway upgrade qualification

Run `test/devin-qualification/qualify.sh` with Go, Node.js 20 or later, . Set `QUALIFY_GATE` to an executable to wrap each build and test run, for example a job queue that limits load. The runner archives each pinned revision into a temporary directory, builds the normal server entry point with two Go workers, and prints the directory containing its logs and normalized results. After the loopback checks it runs `go test -p=2 ./...` for each revision.

The client uses the launcher's OpenAI Chat Completions route and exact `devin/swe-2` model ID. Each gateway binds to a free loopback port with a generated configuration and a synthetic file-backed Devin credential. The fake upstream accepts the native Connect-RPC `GetChatMessage` protocol on loopback.

The expected result for both revisions is one matching entry in `/v1/models` and two SSE streams ending in `[DONE]`. The first stream returns one function call with the expected ID and arguments. The client derives the result from those arguments and sends it back with that ID. The upstream checks the assistant call and the linked result before sending its first text delta. It waits until the client receives that delta before finishing the stream.

This fixture tests the binary's routing and translation with an embedded catalog and a synthetic account. A production decision also depends on live Devin authentication, account-specific models, and the deployed configuration.
