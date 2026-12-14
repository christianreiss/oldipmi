.pragma library
.import "format.js" as Format
// The stages of a connection as oldipmi-core reports them, how a failed
// connection reads, and whether a session is open.
var stages = [
    { id: "logging_in", name: "Logging in", failed: "Login failed" },
    { id: "discovering", name: "Discovering console", failed: "Console discovery failed" },
    { id: "connecting", name: "Connecting", failed: "Console connection failed" }
];
function stageIndex(id) {
    for (var i = 0; i < stages.length; ++i)
        if (stages[i].id === id) return i;
    return id === "connected" ? stages.length : -1;
}
function failedTitle(id) {
    var i = stageIndex(id);
    return i >= 0 && i < stages.length ? stages[i].failed : "Connection failed";
}
// "Step 2 of 3 · Discovering console": a stage's place, counted from one.
function stepLabel(i) {
    return "Step " + (i + 1) + " of " + stages.length + " · " + stages[i].name;
}
// The backend reports "<Stage> failed: <cause>". The stage is the heading, so
// only the cause is shown as the technical detail.
function errorDetail(message) {
    return Format.capitalized((message || "").replace(/^[A-Za-z ]+ failed: /, ""));
}
// The most likely next step for each class of error the backend names in an
// error's code (testdata/ipc/names.json, codes), and the words that tell the
// class of an error without one, tried in this order.
var errorHints = [
    ["dns", /no such host|server misbehaving/i, "Check the BMC address; it does not resolve in DNS."],
    ["unreachable", /i\/o timeout|deadline exceeded|no route to host|network is unreachable/i, "The BMC did not answer. Check that it is reachable from this computer (VPN, management network)."],
    ["refused", /connection refused/i, "The BMC refused the connection. Its web or KVM service may be disabled or on another port."],
    // OldIPMI accepts any certificate and TLS from 1.0, so what is left is
    // mostly a BMC that demands a client certificate.
    ["tls", /certificate|x509|tls:|handshake/i, "The secure connection (TLS) to the BMC failed, although OldIPMI accepts any certificate and old TLS versions. If the BMC demands a client certificate, select one in the connection's advanced options, or set the console mode to HTML5. See the technical details below."],
    ["auth", /rejected login|login was not accepted|status 401|status 403|token rejected|551/i, "Check the username and password. Some BMCs also lock an account after failed attempts."],
    ["text_mode", /text mode/i, "The server's screen is in text mode, which OldIPMI cannot draw for this BMC yet. Use the BMC's own web console until the server switches to graphics."]
];
// The most likely next step for an error, or "": by the class the backend
// named, else (no code, or one this version does not know) by its words.
function errorHint(message, code) {
    var i, m = errorDetail(message);
    for (i = 0; i < errorHints.length; ++i)
        if (errorHints[i][0] === code) return errorHints[i][2];
    for (i = 0; i < errorHints.length; ++i)
        if (errorHints[i][1].test(m)) return errorHints[i][2];
    return "";
}
// Whether a profile's session is open: listed in sessions (the controller's)
// and not disconnected, as Controller::isOpen answers; QML asks here so that
// its bindings follow sessions.
function isOpen(sessions, id) {
    var s = sessions[id];
    return !!s && s.state !== "disconnected";
}
