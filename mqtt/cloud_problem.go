package mqtt

// Why a Bambu Cloud printer's card says it cannot be reached. LAN printers get
// a plain sentence from connectProblem (capability.go); a cloud printer is not
// reached by IP address, so these sentences never mention one. They never carry
// a token, an account id or a raw server error: those are in the log only.
//
// The same sentences are in web/i18n so the card can translate them.
const (
	// The saved sign-in expired, or Bambu rejected it.
	CloudProblemSignIn = "Your Bambu sign-in has expired or was rejected. Sign in again in Settings, Bambu Cloud."
	// A cloud printer is saved but no Bambu account is linked.
	CloudProblemNotLinked = "No Bambu account is linked. Sign in in Settings, Bambu Cloud."
	// Bambu Cloud refused the connection several times, or Bridge is holding
	// off after repeated failures to stay within Bambu's limits.
	CloudProblemHeld = "Bambu Cloud keeps refusing or dropping the connection, so Bridge is waiting and will try again by itself. Restarting Bridge does not help."
	// The session dropped or could not be made yet; the next attempt is due.
	CloudProblemLost = "Bridge lost its connection to Bambu Cloud and is reconnecting."
	// Bambu Cloud did not accept the subscription for this one printer.
	CloudProblemSubscribe = "Bambu Cloud did not answer for this printer. Bridge tries again every few minutes."
)

// noSessionProblem is the card text for cloud printers when there is no
// session to connect with. Anything it does not know reads as not linked.
func noSessionProblem(kind string) string {
	if kind == CloudProblemSignIn {
		return CloudProblemSignIn
	}
	return CloudProblemNotLinked
}

// setProblem records why the cloud printers are down and shows it on every
// one of their cards. Called by the loop after each failed attempt, when no
// connection is up, so every listed printer is disconnected.
func (r *cloudRunner) setProblem(problem string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problem = problem
	for _, p := range r.printers {
		markDisconnectedWhy(p.Name, problem)
	}
}

// problemForState is the card text for a failed connection in the given state.
func problemForState(state string) string {
	switch state {
	case CloudStateAuthFailed:
		return CloudProblemSignIn
	case CloudStateHeld:
		return CloudProblemHeld
	}
	return CloudProblemLost
}
