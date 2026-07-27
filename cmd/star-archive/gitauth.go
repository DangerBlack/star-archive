package main

// gitConfigArgs returns `-c key=value` arguments prepended to every git
// invocation.
//
// Deliberately NOT `git config --global`: writing a global config requires a
// writable HOME, which breaks a read-only container running as an unprivileged
// user, and it leaves the credential-helper definition on disk. Passing the
// config per-invocation means nothing is ever written, so the tool works with
// no writable home at all.
//
// The helper body is quoted so ${GITHUB_TOKEN} stays unexpanded here and is
// resolved by the shell git spawns, reading it from the environment. The literal
// token therefore never lands in a config file, in DEST, or in S3. It is scoped
// to github.com so a redirect elsewhere cannot harvest it, and answers only
// `get`.
func gitConfigArgs() []string {
	const helper = `!f() { test "$1" = get && { echo "username=x-access-token"; echo "password=${GITHUB_TOKEN}"; }; }; f`
	return []string{
		"-c", "credential.https://github.com.helper=" + helper,
		"-c", "credential.https://github.com.useHttpPath=false",
		// NOTE: safe.directory is deliberately NOT set here. Git ignores it when
		// it comes from -c or GIT_CONFIG_* -- honoring it there would let any
		// caller bypass the ownership check. It must live in a config file, so
		// the Dockerfile sets it with `git config --system` at build time, as
		// root, which also keeps the runtime filesystem read-only.
		// Never block waiting for interactive input: without this a repo that
		// somehow prompts would hang the worker until its timeout.
		"-c", "core.askPass=",
	}
}
