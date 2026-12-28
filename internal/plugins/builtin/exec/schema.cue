#Config: {
	// up runs once when the step starts. A nonzero exit fails the step. Its
	// stdout, with surrounding whitespace removed, is the "stdout" output.
	up: #Exec

	// check tells a persistent step whether its effect exists. Exit 0 means
	// it exists, and up does not run again. Exit 1 means it does not, and up
	// runs. Any other exit is an error and up does not run. A step in setup
	// needs a check. A step in env does not use it.
	check?: #Exec

	// down runs on teardown. Unset, teardown runs nothing.
	down?: #Exec

	// proxy sets the proxy environment variables and the kevin CA for up and
	// down, so their requests go through the kevin proxy and show in the
	// console.
	proxy?: bool

	// egress lists external hosts that the commands can reach when
	// proxy.egress.deny is true. The hosts are available to all proxy clients.
	egress?: [...string]
}

#Exec: {
	// command is the program and its arguments. There is no shell: use
	// ["sh", "-c", "..."] for shell features.
	command!: [string, ...string]

	// cwd is the working directory. A relative path resolves against the
	// project directory, which is also the default.
	cwd?: string

	// env sets additional environment variables for the command.
	env?: [string]: string
}
