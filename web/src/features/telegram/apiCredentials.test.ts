import { describe, expect, it } from "vitest";
import { checkApiCredentials } from "./apiCredentials";

const hash = "0123456789abcdef0123456789ABCDEF";

describe("checkApiCredentials", () => {
  it("accepts a blank pair only when the server has its own credentials", () => {
    expect(checkApiCredentials({ appId: "", appHash: " " }, false)).toEqual({ ok: true, value: {} });
    expect(checkApiCredentials({ appId: "", appHash: "" }, true)).toEqual({ ok: false, value: {} });
  });

  it("never sends half a pair", () => {
    expect(checkApiCredentials({ appId: "12345", appHash: "" }, false)).toMatchObject({ ok: false, value: {}, hashError: "apiCredentials.hashRequired" });
    expect(checkApiCredentials({ appId: "", appHash: hash }, false)).toMatchObject({ ok: false, value: {}, idError: "apiCredentials.idRequired" });
  });

  it("rejects malformed values", () => {
    for (const appId of ["0", "-5", "12a", "1.5", "1e3", "2147483648"]) {
      expect(checkApiCredentials({ appId, appHash: hash }, false).idError).toBe("apiCredentials.idInvalid");
    }
    for (const appHash of ["abc", `${hash}0`, "z".repeat(32)]) {
      expect(checkApiCredentials({ appId: "1", appHash }, false).hashError).toBe("apiCredentials.hashInvalid");
    }
  });

  it("trims pasted values and sends a numeric ID", () => {
    expect(checkApiCredentials({ appId: " 12345 ", appHash: ` ${hash}\n` }, true)).toEqual({ ok: true, value: { app_id: 12345, app_hash: hash } });
  });
});
