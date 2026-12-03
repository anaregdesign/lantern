# Environment reference command

`main` passes an empty [envconfig](../../envconfig) snapshot to
[provider](../../../provider), then renders its registered defaults with
[envdoc](..). It writes Markdown to stdout or to the requested path.
`make envdoc`, repository generation, and CI invoke this command.
