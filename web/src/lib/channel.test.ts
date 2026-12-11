import { describe, expect, it } from "vitest";
import { parseChannelId } from "./channel";

describe("parseChannelId", () => {
  it("accepts bare IDs and the Bot API -100 form", () => {
    expect(parseChannelId("1234567890")).toBe(1234567890);
    expect(parseChannelId(" -1001234567890 ")).toBe(1234567890);
  });
  it("takes the ID out of a private message link, not the message number", () => {
    expect(parseChannelId("https://t.me/c/1234567890/57")).toBe(1234567890);
    expect(parseChannelId("t.me/c/1234567890")).toBe(1234567890);
    expect(parseChannelId("https://t.me/publicname/57")).toBeNull();
  });
  it("rejects junk, zero and unsafe integers", () => {
    expect(parseChannelId("")).toBeNull();
    expect(parseChannelId("@mychannel")).toBeNull();
    expect(parseChannelId("0")).toBeNull();
    expect(parseChannelId("99999999999999999999")).toBeNull();
  });
});
