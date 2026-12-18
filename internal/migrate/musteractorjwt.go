package migrate

// setMusterActorJWTAudience writes muster's OAuth resource identifier as the
// release's muster.actorJwt.audiences, the audience of its Actor JWT, as serve composes it into a new agent,
// so an agent composed before has its muster calls carry the Actor's JWT too.
// An empty audience changes nothing; so does a release that has it already.
func setMusterActorJWTAudience(values map[string]any, audience string, ch *ValueChanges) {
	if audience == "" {
		return
	}
	muster, _ := values["muster"].(map[string]any)
	if muster == nil {
		muster = map[string]any{}
	}
	actorJWT, _ := muster["actorJwt"].(map[string]any)
	if audiences, _ := actorJWT["audiences"].([]any); len(audiences) == 1 && audiences[0] == audience {
		return
	}
	if actorJWT == nil {
		actorJWT = map[string]any{}
	}
	actorJWT["audiences"] = []any{audience}
	muster["actorJwt"] = actorJWT
	values["muster"] = muster
	ch.Set = append(ch.Set, "muster.actorJwt.audiences="+audience)
}
