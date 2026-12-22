// WebAuthn calls in the JSON shape Kratos v1.3 exchanges through flow nodes.

/** The browser or the user did not complete the passkey prompt. */
export class PasskeyError extends Error {
  readonly code: "passkey_cancelled" | "passkey_exists" | "passkey_failed";

  constructor(code: PasskeyError["code"]) {
    super(code);
    this.name = "PasskeyError";
    this.code = code;
  }
}

export const passkeysSupported = () => typeof window.PublicKeyCredential === "function" && "credentials" in navigator;

export function toBase64Url(buf: ArrayBuffer): string {
  let s = "";
  for (const b of new Uint8Array(buf)) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export function fromBase64Url(text: string): ArrayBuffer {
  const raw = atob(text.replace(/-/g, "+").replace(/_/g, "/"));
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out.buffer;
}

type JsonDescriptor = Omit<PublicKeyCredentialDescriptor, "id"> & { id: string };
type JsonRequest = Omit<PublicKeyCredentialRequestOptions, "challenge" | "allowCredentials"> & {
  challenge: string;
  allowCredentials?: JsonDescriptor[];
};
type JsonCreation = Omit<PublicKeyCredentialCreationOptions, "challenge" | "user" | "excludeCredentials"> & {
  challenge: string;
  user: Omit<PublicKeyCredentialUserEntity, "id"> & { id: string };
  excludeCredentials?: JsonDescriptor[];
};

const decodeList = (list?: JsonDescriptor[]) => list?.map((c) => ({ ...c, id: fromBase64Url(c.id) }));

function toPasskeyError(err: unknown): PasskeyError {
  if (err instanceof PasskeyError) return err;
  const name = err instanceof DOMException ? err.name : "";
  if (name === "NotAllowedError" || name === "AbortError") return new PasskeyError("passkey_cancelled");
  if (name === "InvalidStateError") return new PasskeyError("passkey_exists");
  return new PasskeyError("passkey_failed");
}

/** Signs the challenge of a login flow (`passkey_challenge`) and returns the value for `passkey_login`. */
export async function getPasskey(optionsJson: string): Promise<string> {
  try {
    const { publicKey } = JSON.parse(optionsJson) as { publicKey: JsonRequest };
    const cred = (await navigator.credentials.get({
      publicKey: { ...publicKey, challenge: fromBase64Url(publicKey.challenge), allowCredentials: decodeList(publicKey.allowCredentials) },
    })) as PublicKeyCredential | null;
    if (!cred) throw new PasskeyError("passkey_cancelled");
    const r = cred.response as AuthenticatorAssertionResponse;
    return JSON.stringify({
      id: cred.id,
      rawId: toBase64Url(cred.rawId),
      type: cred.type,
      response: {
        authenticatorData: toBase64Url(r.authenticatorData),
        clientDataJSON: toBase64Url(r.clientDataJSON),
        signature: toBase64Url(r.signature),
        userHandle: r.userHandle ? toBase64Url(r.userHandle) : "",
      },
    });
  } catch (err) {
    throw toPasskeyError(err);
  }
}

/** Creates a passkey from a settings flow (`passkey_create_data`) and returns the value for `passkey_settings_register`. */
export async function createPasskey(optionsJson: string): Promise<string> {
  try {
    const { publicKey } = JSON.parse(optionsJson) as { publicKey: JsonCreation };
    const cred = (await navigator.credentials.create({
      publicKey: {
        ...publicKey,
        challenge: fromBase64Url(publicKey.challenge),
        user: { ...publicKey.user, id: fromBase64Url(publicKey.user.id) },
        excludeCredentials: decodeList(publicKey.excludeCredentials),
      },
    })) as PublicKeyCredential | null;
    if (!cred) throw new PasskeyError("passkey_cancelled");
    const r = cred.response as AuthenticatorAttestationResponse;
    return JSON.stringify({
      id: cred.id,
      rawId: toBase64Url(cred.rawId),
      type: cred.type,
      response: { attestationObject: toBase64Url(r.attestationObject), clientDataJSON: toBase64Url(r.clientDataJSON) },
    });
  } catch (err) {
    throw toPasskeyError(err);
  }
}
