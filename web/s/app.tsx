import { useSignalEffect } from "@preact/signals";
import { useEffect, useMemo, useRef } from "preact/hooks";
import { tg } from "../shared/tg";
import { Skeleton } from "./components";
import { ListSkeleton } from "./components/loading";
import { uiLanguage } from "./language";
import { starting } from "./my-chats";
import { backDecision } from "./nav";
import type { Page } from "./nav";
import { AdsPage } from "./pages/ads";
import { ApplicationsPage } from "./pages/applications";
import { ChatPage } from "./pages/chat";
import { ClaimPage } from "./pages/claim";
import { CopySettingsPage } from "./pages/copy-settings";
import { DonePage, ExpiredPage } from "./pages/common";
import { FeaturePage } from "./pages/feature";
import { HomePage } from "./pages/home";
import { LanguagePage } from "./pages/language";
import { GlobalBlacklistPage, ListsPage } from "./pages/lists";
import { AlertsPage, MaintainerChatsPage, MaintainerChatSettingsPage, MaintainerPage } from "./pages/maintainer";
import { UpdatesPage } from "./pages/updates";
import { ClassifierPage } from "./pages/classifier";
import { AnnouncementsPage } from "./pages/announcements";
import { MyDataPage } from "./pages/my-data";
import { PrivacyPage } from "./pages/privacy";
import { closeOpenSheet, dirty, EntryContext, expired, go, saving, stack, unsaved } from "./store";
import { settingsText } from "./text";

function PageView({ page }: { page: Page }) {
  const text = settingsText();
  switch (page.kind) {
    case "home":
      return <HomePage page={page} />;
    case "chat":
      return <ChatPage page={page} />;
    case "feature":
      return <FeaturePage chatID={page.chatID} spec={page.spec} form={page.form} />;
    case "copySettings":
      return <CopySettingsPage chatID={page.chatID} titles={page.titles} />;
    case "lists":
      return <ListsPage chatID={page.chatID} list={page.list} />;
    case "applications":
      return <ApplicationsPage chatID={page.chatID} canEditSettings={page.canEditSettings} initialFilter={page.filter} />;
    case "ads":
      return <AdsPage chatID={page.chatID} />;
    case "claim":
      return <ClaimPage chatID={page.chatID} />;
    case "purged":
      return <DonePage title={text.purgedTitle} message={text.purgedMessage} />;
    case "myData":
      return <MyDataPage />;
    case "language":
      return <LanguagePage current={page.current} />;
    case "deleted":
      return <DonePage title={text.deletedTitle} />;
    case "privacy":
      return <PrivacyPage />;
    case "maintainer":
      return <MaintainerPage hasClassifier={page.hasClassifier} />;
    case "maintainerChats":
      return <MaintainerChatsPage />;
    case "maintainerChatSettings":
      return <MaintainerChatSettingsPage group={page.group} />;
    case "globalBlacklist":
      return <GlobalBlacklistPage />;
    case "alerts":
      return <AlertsPage />;
    case "updates":
      return <UpdatesPage />;
    case "classifier":
      return <ClassifierPage />;
    case "announcements":
      return <AnnouncementsPage />;
    default: {
      const unhandled: never = page;
      return unhandled;
    }
  }
}

async function back() {
  if (closeOpenSheet()) {
    return;
  }
  const top = stack.value[stack.value.length - 1];
  const decision = backDecision({ saving: saving.value, dirty: dirty.value });
  if (!top || decision === "ignore") {
    return;
  }
  const text = settingsText();
  if (decision === "confirm" && !(await tg.showPopup({
    message: text.discardChanges,
    confirmText: text.discard,
    cancelText: text.cancel,
    destructive: true,
  }))) {
    return;
  }
  go({ type: "pop" }, top.id);
}

export function App() {
  useEffect(() => tg.backButton.onClick(() => void back()), []);

  useSignalEffect(() => {
    if (stack.value.length > 1 && !expired.value) {
      tg.backButton.show();
    } else {
      tg.backButton.hide();
    }
  });

  useSignalEffect(() => {
    if (unsaved.value && !expired.value) {
      tg.enableClosingConfirmation();
    } else {
      tg.disableClosingConfirmation();
    }
  });

  const pages = stack.value;
  const top = pages[pages.length - 1]!;
  const previousDepth = useRef(pages.length);
  // Pages below the top one may change too, which is no navigation.
  const motion = useMemo(() => pages.length < previousDepth.current ? "pop" : "push", [top.id]);
  useEffect(() => {
    previousDepth.current = pages.length;
    window.scrollTo(0, 0);
  }, [top.id]);

  // Reading the language here renders every page again when it changes.
  void uiLanguage.value;
  if (expired.value) {
    return <main class="app"><ExpiredPage /></main>;
  }
  if (starting.value) {
    // The saved language is not applied yet, so the group list skeleton has no header text.
    return <main class="app">{top.page.kind === "home" ? <ListSkeleton rows={4} stats /> : <Skeleton rows={3} />}</main>;
  }
  return (
    <main class="app">
      <div class="settings-page" data-motion={motion} key={top.id}>
        <EntryContext.Provider value={top.id}>
          <PageView page={top.page} />
        </EntryContext.Provider>
      </div>
    </main>
  );
}
