- **A turn an agent asks for stops after 120 minutes by default.** A stuck
  `ask_agent`, `start_agent` or `review_turn` turn, or a delivered result, no
  longer holds its workspace and a turns-at-once place until someone presses
  Stop: it ends failed with reason timeout, and the asker is told it timed
  out. Set `[limits] max_minutes_per_asked_turn` (0 is off), or pass
  `timeout_minutes` to the tool. Your own turns and `run_command` keep their
  limits.
