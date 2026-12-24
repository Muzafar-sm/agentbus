- **`agentbus packages check` refuses a package whose inputs offer a value no
  agent can use**, such as an empty mode, or a harness that fits none of the
  accesses offered. It names the value. `POST /api/v0/packages/check` does too.
