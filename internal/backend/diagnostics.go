package backend

// PreparationDiagnostic contains bounded operational evidence, never the native
// spec, credentials, startup script, or accepted-job metadata.
type PreparationDiagnostic struct {
	Name, UID, Base, Phase                              string
	Stage, Cause                                        string
	Attempts                                            uint
	Replacements                                        int
	ExecutionPossible                                   bool
	RunnerExit, RunnerLog, GuestOutput, GuestServiceLog string
	ObserverError                                       string
	MAC, IP, ARP                                        string
	ReadErrors                                          []string
}
