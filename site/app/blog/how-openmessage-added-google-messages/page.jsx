import { Post, postMetadata } from "../../../components/post";
import { Receipts } from "../../../components/receipts";
import { RELEASE } from "../../../data/facts";

const slug = "how-openmessage-added-google-messages";

export const metadata = postMetadata(slug);

export default function GoogleMessagesPost() {
  return (
    <Post
      slug={slug}
      lead="Google Messages carries SMS and RCS from an Android phone. OpenMessage pairs with it, receives new messages as they arrive and stores them in the same table as WhatsApp and Signal messages."
    >
      <p>
        In April I wrote that the Google connection recovered cleanly when something went wrong,
        but version {RELEASE.version} cannot renew an expired Google Messages login, so you pair
        again when it lapses.
      </p>

      <h2>Pairing</h2>
      <p>
        OpenMessage links to your phone the way Google Messages for web does, through a fork of
        mautrix-gmessages, an open-source library that Google does not support. You can pair by
        scanning a QR code with the Google Messages app. You can also give OpenMessage the cookies
        your browser holds for <code>messages.google.com</code>, then tap a matching emoji on your
        phone.
      </p>
      <Receipts
        ids={["gmessagesFork", "googleQrPairing", "googleCookiePairing", "googleEmojiConfirm"]}
      />
      <p>
        <a
          href="https://support.google.com/messages/answer/9077245?co=GENIE.Platform%3DDesktop&hl=en"
          rel="noopener"
        >
          Google no longer offers QR pairing
        </a>{" "}
        in the US, so US users pair with cookies. The unreleased code on <code>main</code> drops QR
        pairing and has you sign in to Google inside the app, which collects the cookies for you. If
        that sign-in gives you trouble, you can still paste cookies or a cURL request.
      </p>
      <Receipts ids={["googleQrRetired", "mainGoogleSignIn", "mainPairingFallback"]} />

      <h2>The live event path</h2>
      <p>
        After you pair, OpenMessage holds a session with Google and takes each event as Google
        sends it. It writes each incoming message to the local database and tells the app&rsquo;s
        interface which conversation changed, so the thread redraws.
      </p>
      <Receipts ids={["googleHandleMessage", "googleStoreMessage", "googleNotifyUi"]} />

      <h2>One table for every network</h2>
      <p>
        OpenMessage stores Google Messages, WhatsApp and Signal messages in the same{" "}
        <code>messages</code> table (some live Google Messages rows have an empty{" "}
        <code>source_platform</code> value). A search in the app or a call to{" "}
        <code>search_messages</code> can find matches across all three, and the sidebar lists their
        conversations.
      </p>
      <Receipts ids={["messagesDb", "searchIndex", "toolRegistry"]} />

      <h2>What breaks</h2>
      <p>
        The cookies behind a Google Messages login rotate, and the login can expire when
        OpenMessage stays offline for a while. On <code>main</code>, OpenMessage can refresh
        Google&rsquo;s cookies from your local Chrome profile. The supervisor retries temporary
        failures with backoff. If OpenMessage has no way to refresh the cookies, it asks you to pair
        again.
      </p>
      <Receipts ids={["googleRefresh", "supervisorBackoff"]} />
      <p>
        The code on <code>main</code> also compares each network&rsquo;s silence with its own
        recent traffic and flags a network that has gone quiet for longer than that history
        explains.
      </p>
      <Receipts ids={["silenceDefaults", "statusSilence"]} />
    </Post>
  );
}
