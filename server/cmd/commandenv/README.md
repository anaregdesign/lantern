# Server process environment

`Capture` returns an `os.Environ` snapshot for a command invocation. Its only
dependency is Go's standard library. The [Server command](..) and
[authfixture](../authfixture) use it at their process boundary before handing
input to [provider](../../provider) or calculating child-process overrides.
