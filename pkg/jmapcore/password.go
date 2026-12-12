package jmapcore

// HdrPassword carries a Basic login's password, base64, from jmap-login to
// the backend under storage.mail_crypt user_key: password only, on the
// internal mTLS hop: the backend opens the user's key with it (MAILCRYPT
// §14.4). Like every X-Yarilo- header, jmap-login strips it from the
// client's request first, and the backend reads it only past its trust gate.
const HdrPassword = "X-Yarilo-Password"
