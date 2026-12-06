import QtQuick
import QtQuick.Controls
import Quickshell
import Quickshell.Io
import "../lib/Util.js" as U
import "../lib/Labels.js" as L
import "../lib/Emoji.js" as Emoji
import "../lib/Registry.js" as Reg

// The message box, as WhatsApp Web's: the + (documents, photos and videos,
// audio), the emoji and sticker panel, the text (growing to a few lines,
// with your draft kept per chat), and the microphone, or send once there's
// text. Over it: the message you're answering. Recording a voice note
// turns it into the recorder. Editing one of yours has its own dialog
// (DialogHost.qml), the box and its draft left as they are.
Item {
  id: box
  property var app: Reg.service
  property var win
  property var view
  property string chat: ""
  readonly property var t: app.theme
  readonly property var wa: app.wa
  readonly property var c: wa.chat(chat)
  readonly property bool group: chat.indexOf("@g.us") > 0
  readonly property bool hasText: input.text.trim().length > 0
  readonly property var replyTo: view ? view.replyTo : null

  height: pill.height + top.height + t.sp(10) + t.sp(8) + (panel.visible ? panel.height : 0) + (mentions.visible ? mentions.height : 0)

  function focusInput() { input.forceActiveFocus() }
  function insert(s) {
    var at = input.cursorPosition
    input.insert(at, s)
    input.cursorPosition = at + s.length
    input.forceActiveFocus()
  }

  // ------------------------------------------------------------ drafts
  property bool _loading: false
  // Leaving the chat mid-recording drops the note: it never goes elsewhere.
  onChatChanged: { box.stopRecording(false); box.loadDraft() }
  Component.onCompleted: box.loadDraft()
  Connections {
    target: box.app
    function onDraftEpochChanged() { draftSave.stop(); pausedSoon.stop(); box.loadDraft() }
    function onSettingsLoadedChanged() { box.loadDraft() }
  }
  function loadDraft() {
    if (draftSave.running) {
      box.app.setDraft(draftSave.chat, draftSave.text, draftSave.account, draftSave.epoch)
      draftSave.stop()
    }
    box._loading = true
    input.text = box.app.draft(box.chat)
    input.cursorPosition = input.length
    box._loading = false
    box.mentionNames = ({})
    box.linkClosed = ""
    box.linkAsked = ""
    box.linkUrl = ""
    linkSoon.restart()
    box.emojiAt = -1
    box.emojiDismissed = -1
    panel.visible = false
  }
  Timer { id: draftSave; interval: 700; property string chat: ""; property string text: ""; property string account: ""; property int epoch: 0; onTriggered: box.app.setDraft(chat, text, account, epoch) }

  // ------------------------------------------------------------ typing
  property real _lastTyping: 0
  // "paused" goes to the chat typed in, even if another is open by then.
  Timer { id: pausedSoon; interval: 4000; property string chat: ""; onTriggered: box.wa.typingState(chat, "paused") }
  function typed() {
    if (box._loading) return
    draftSave.account = box.app.draftAccount
    draftSave.epoch = box.app.draftEpoch
    draftSave.chat = box.chat
    draftSave.text = input.text
    draftSave.restart()
    if (!input.text) { pausedSoon.stop(); if (box._lastTyping) { box.wa.typingState(box.chat, "paused"); box._lastTyping = 0 } return }
    if (Date.now() - box._lastTyping > 3000) { box._lastTyping = Date.now(); box.wa.typingState(box.chat, "composing") }
    pausedSoon.chat = box.chat
    pausedSoon.restart()
  }

  // ------------------------------------------------------------ mentions
  // "@Name" in the box stands for "@number" in what's sent (the hidden id
  // when the number isn't known), and "@todos" for "@all": everyone, as
  // WhatsApp Web's first row. ↑ ↓ pick in the list, Enter or Tab take it.
  property var mentionNames: ({})
  property string mentionQuery: ""
  property int mentionAt: -1
  property int mentionIndex: 0
  readonly property var members: {
    var p = box.wa.profile(box.chat)
    return p && p.members ? p.members.filter(function(x) { return !x.me }) : []
  }
  readonly property string everyoneWord: box.app.tr("everyone", "todos")
  readonly property var mentionMatches: {
    if (box.mentionAt < 0) return []
    var q = U.fold(box.mentionQuery)
    var out = box.members.filter(function(x) {
      var n = x.name || x.push || x.phone
      return !q || U.fold(n).indexOf(q) >= 0 || String(x.phone).indexOf(q) >= 0
    })
    if (box.members.length && (U.fold(box.everyoneWord).indexOf(q) === 0 || "all".indexOf(q) === 0)) out.unshift({ all: true })
    return out
  }
  onMentionQueryChanged: box.mentionIndex = 0
  onMentionAtChanged: box.mentionIndex = 0
  onMentionIndexChanged: mentionList.positionViewAtIndex(box.mentionIndex, ListView.Contain)
  function checkMention() {
    if (!box.group) { box.mentionAt = -1; return }
    var upto = input.text.slice(0, input.cursorPosition)
    var m = upto.match(/(^|\s)@([^\s@]{0,30})$/)
    if (m) { box.mentionAt = upto.length - m[2].length - 1; box.mentionQuery = m[2] }
    else box.mentionAt = -1
  }
  function pickMention(x) {
    var name = x.all ? box.everyoneWord : x.name || (x.push ? x.push : U.phone(x.phone))
    var label = "@" + name
    var start = box.mentionAt
    var end = input.cursorPosition
    input.remove(start, end)
    input.insert(start, label + " ")
    input.cursorPosition = start + label.length + 1
    var map = box.mentionNames
    map[label] = x.all ? "@all" : "@" + (x.phone || String(x.jid).split("@")[0])
    box.mentionNames = map
    box.mentionAt = -1
  }
  function withMentions(text) {
    var map = box.mentionNames
    var keys = Object.keys(map).sort(function(a, b) { return b.length - a.length })
    for (var i = 0; i < keys.length; i++) text = text.split(keys[i]).join(map[keys[i]])
    return text
  }

  // ------------------------------------------------------------ emoji by name
  // ":cora" (a colon and two letters or more) offers the emoji whose names
  // have them in a strip over the box, as WhatsApp Web's. Once open it goes
  // on over single spaces (":cora verde") while it still finds some.
  property string emojiQuery: ""
  property int emojiAt: -1
  property int emojiDismissed: -1
  property int emojiIndex: 0
  readonly property var emojiMatches: {
    if (box.emojiAt < 0) return []
    return Emoji.search(box.emojiQuery, 40, box.app.lang, panel.recent)
  }
  onEmojiQueryChanged: box.emojiIndex = 0
  onEmojiIndexChanged: stripList.positionViewAtIndex(box.emojiIndex, ListView.Contain)
  function checkEmoji() {
    var tk = Emoji.token(input.text.slice(0, input.cursorPosition), box.emojiAt, box.app.lang)
    var at = tk ? tk.at : -1
    if (tk && tk.end) box.emojiDismissed = at
    else if (at !== box.emojiDismissed) box.emojiDismissed = -1
    if (at < 0 || at === box.emojiDismissed) { box.emojiAt = -1; return }
    box.emojiQuery = tk.query
    box.emojiAt = at
  }
  function pickEmoji(g) {
    var start = box.emojiAt
    var end = input.cursorPosition
    box.emojiAt = -1
    input.remove(start, end)
    input.insert(start, g)
    input.cursorPosition = start + g.length
    panel.remember(g)
    input.forceActiveFocus()
  }

  // ------------------------------------------------------------ link preview
  // The first link in the box is offered a preview over it; its page is
  // asked only once that's clicked, as the page sees who asks before
  // anything is sent. The preview goes along with the message unless closed
  // (the ✕). The link is found as the bridge finds it.
  property string linkUrl: ""
  property string linkClosed: ""
  property string linkAsked: ""
  readonly property bool linkOffered: !!box.linkUrl && box.linkUrl !== box.linkClosed && box.linkUrl !== box.linkAsked
  readonly property string linkHost: box.linkUrl.replace(/^https?:\/\//i, "").split(/[\/?#]/)[0].replace(/^.*@/, "")
  // false while asked, the preview once here, null when the page has none.
  readonly property var linkInfo: box.linkUrl && box.linkUrl === box.linkAsked && box.linkUrl !== box.linkClosed ? box.wa.linkPreview(box.linkUrl) : null
  readonly property bool linkLoading: box.linkInfo === false
  readonly property bool linkReady: !!box.linkInfo && typeof box.linkInfo === "object"
  Timer { id: linkSoon; interval: 500; onTriggered: box.checkLink() }
  function firstUrl(text) {
    var ws = String(text).split(/\s+/)
    for (var i = 0; i < ws.length; i++) if (/^https?:\/\//.test(ws[i])) return ws[i].replace(/[.,;:!?)]+$/, "")
    return ""
  }
  function checkLink() { box.linkUrl = box.firstUrl(input.text) }
  function askLink() {
    box.linkAsked = box.linkUrl
    box.wa.askLinkPreview(box.linkUrl)
    input.forceActiveFocus()
  }

  // ------------------------------------------------------------ send
  function send() {
    var text = input.text.trim()
    if (!text) return
    linkSoon.stop()
    var url = box.firstUrl(text)
    var preview = box.linkReady && box.linkInfo.url === url && url !== box.linkClosed ? box.linkInfo : null
    box.wa.sendText(box.chat, box.withMentions(text), box.replyTo ? box.replyTo.id : "", preview)
    box.view.replyTo = null
    box.clear()
    input.forceActiveFocus()
  }
  // The box empty again, its draft too.
  function clear() {
    box._loading = true
    input.text = ""
    box._loading = false
    box.mentionNames = ({})
    box.linkUrl = ""
    box.linkClosed = ""
    box.linkAsked = ""
    draftSave.stop()
    box.app.setDraft(box.chat, "")
    pausedSoon.stop()
    if (box._lastTyping) { box.wa.typingState(box.chat, "paused"); box._lastTyping = 0 }
  }

  // The preview of files to send, as WhatsApp Web's: what you'd begun to
  // type goes along as their caption, and leaves the box once they're sent.
  function preview(args) {
    var text = input.text
    args.chat = box.chat
    args.reply = box.replyTo ? box.replyTo.id : ""
    args.caption = text
    var chat = box.chat
    if (text.trim()) args.onSent = function() {
      if (box.chat === chat) box.clear()
      else box.app.setDraft(chat, "")
    }
    // Sent or not, back to the box, for the next one.
    args.onClose = function() { input.forceActiveFocus() }
    box.win.dialog("sendFiles", args)
    if (box.view) box.view.replyTo = null
  }

  // Your last message, to edit with ↑ in an empty box.
  function editLast() {
    var h = box.wa.history(box.chat)
    if (!h) return false
    for (var i = h.msgs.length - 1; i >= 0; i--) {
      var m = h.msgs[i]
      if (!m.from_me) continue
      if (m.kind === "text" && Date.now() / 1000 - m.ts < 15 * 60) { box.view.startEdit(m); return true }
      return false
    }
    return false
  }

  function wrap(mark) {
    var a = input.selectionStart, b = input.selectionEnd
    if (a === b) { input.insert(a, mark + mark); input.cursorPosition = a + mark.length; return }
    var sel = input.selectedText
    input.remove(a, b)
    input.insert(a, mark + sel + mark)
    input.select(a, a + sel.length + mark.length * 2)
  }

  // The clipboard and the file chooser answer later: if another chat is open
  // by then, what they bring is dropped, never sent there.
  function paste() {
    var chat = box.chat
    box.app.readClipboard(function(r) {
      if (box.chat !== chat) { if (r.image) Quickshell.execDetached(["rm", "-f", r.image]); return }
      // A picture (a screenshot, say) goes to the preview, as one attached
      // does.
      if (r.image || (r.files && r.files.length)) box.preview({ files: r.image ? [r.image] : r.files, temp: !!r.image })
      else if (r.text) box.insert(r.text)
    })
  }

  function attach(kind) {
    var chat = box.chat
    var tr = box.app.tr
    var filter = kind === "media" ? tr("Photos and videos", "Fotos e vídeos") + " (*.jpg *.jpeg *.png *.webp *.gif *.mp4 *.mov *.m4v *.3gp *.webm *.mkv)"
               : kind === "audio" ? tr("Audio", "Áudio") + " (*.mp3 *.m4a *.ogg *.opus *.aac *.wav *.flac *.amr)" : ""
    box.win.pickFiles(kind === "document" ? tr("Send documents", "Enviar documentos") : kind === "audio" ? tr("Send audio", "Enviar áudio") : tr("Send photos and videos", "Enviar fotos e vídeos"),
                      filter, function(files) {
      if (box.chat !== chat) return
      box.preview({ files: files, asDocument: kind === "document", asAudio: kind === "audio" })
    })
  }

  // ------------------------------------------------------------ voice notes
  property bool recording: false
  property real recStart: 0
  property real recNow: 0
  property string recPath: ""
  property bool recSend: false
  property bool recStopping: false
  property string recChat: ""
  property string recReply: ""
  Process {
    id: recorder
    // ffmpeg closes the file a moment after the stop: by then another chat
    // may be open, so the note goes to the chat it was recorded in, as the
    // reply chosen when it was sent.
    onExited: (code, status) => {
      var path = box.recPath
      var send = box.recSend
      var chat = box.recChat
      box.recording = false
      box.recStopping = false
      box.wa.typingState(chat, "paused")
      if (send && chat && path && (box.recNow - box.recStart) > 700) box.wa.sendFile(chat, path, "ptt", "", box.recReply, true)
      else if (path) Quickshell.execDetached(["rm", "-f", path])
      if (send && box.view && box.chat === chat) box.view.replyTo = null
    }
  }
  Timer { interval: 200; repeat: true; running: box.recording; onTriggered: box.recNow = Date.now() }
  // "recording audio…" for the other side, every few seconds.
  Timer { interval: 5000; repeat: true; running: box.recording; onTriggered: box.wa.typingState(box.recChat, "recording") }
  function startRecording() {
    if (box.recording) return
    box.recPath = box.app.cacheDir + "/voice/" + Date.now() + ".ogg"
    box.recSend = false
    box.recStopping = false
    box.recChat = box.chat
    box.recReply = ""
    recorder.command = ["sh", "-c", 'mkdir -p "$(dirname "$1")" && exec ffmpeg -hide_banner -loglevel error -nostdin -f pulse -i default -ac 1 -ar 48000 -c:a libopus -b:a 32k -application voip -y "$1"', "rec", box.recPath]
    recorder.running = true
    box.recording = true
    box.recStart = Date.now()
    box.recNow = box.recStart
    box.wa.typingState(box.recChat, "recording")
  }
  // The first stop decides: a send already asked for isn't undone by a
  // later chat switch.
  function stopRecording(send) {
    if (!box.recording || box.recStopping) return
    box.recStopping = true
    box.recSend = send
    box.recReply = send && box.replyTo ? box.replyTo.id : ""
    recorder.signal(2)
  }

  // ------------------------------------------------------------ the emoji panel
  EmojiPanel {
    id: panel
    visible: false
    app: box.app
    width: parent.width
    height: Math.min(box.t.sp(380), box.view ? box.view.height * 0.5 : box.t.sp(380))
    y: 0
    chat: box.chat
    onPicked: glyph => box.insert(glyph)
    onSticker: item => { box.wa.sendSticker(box.chat, item, box.replyTo ? box.replyTo.id : ""); if (box.view) box.view.replyTo = null; panel.visible = false }
  }

  // ------------------------------------------------------------ mention list
  Rectangle {
    id: mentions
    visible: box.mentionAt >= 0 && box.mentionMatches.length > 0
    y: panel.visible ? panel.height : 0
    x: box.t.sp(16)
    width: Math.min(parent.width - box.t.sp(32), box.t.sp(420))
    // Up to six rows and a half, the rest scrolled to.
    height: visible ? Math.min(box.mentionMatches.length, 6.5) * box.t.sp(54) + box.t.sp(12) : 0
    radius: box.t.sp(12)
    color: box.t.popup
    border.width: 1
    border.color: box.t.line
    ListView {
      id: mentionList
      y: box.t.sp(6)
      width: parent.width
      height: parent.height - box.t.sp(12)
      clip: true
      boundsBehavior: Flickable.StopAtBounds
      model: box.mentionMatches
      ScrollBar.vertical: ThinScroll { app: box.app }
      delegate: PersonRow {
        required property var modelData
        required property int index
        app: box.app
        width: mentionList.width
        height: box.t.sp(54)
        highlighted: index === box.mentionIndex
        icon: modelData.all ? "groupFilled" : ""
        iconBg: box.t.composer
        jid: modelData.all ? "" : modelData.jid
        name: modelData.all ? box.everyoneWord : modelData.name || ("~" + (modelData.push || U.phone(modelData.phone)))
        sub: modelData.all ? box.app.tr("Mention everyone in the group", "Mencione todos os membros do grupo")
           : modelData.name ? (modelData.push ? "~" + modelData.push : "") : U.phone(modelData.phone)
        onClicked: { box.pickMention(modelData); input.forceActiveFocus() }
      }
    }
  }

  // ------------------------------------------------------------ the bar
  Column {
    id: top
    x: box.t.sp(16)
    y: (panel.visible ? panel.height : 0) + (mentions.visible ? mentions.height : 0) + box.t.sp(6)
    width: parent.width - box.t.sp(32)
    spacing: box.t.sp(4)
    // The link's preview, as it will go, or its offer.
    Item {
      visible: box.linkOffered || box.linkLoading || box.linkReady
      width: parent.width
      height: visible ? (box.linkReady ? linkBox.height : box.t.sp(44)) + box.t.sp(4) : 0
      Rectangle {
        visible: box.linkOffered
        width: parent.width - box.t.sp(48)
        height: box.t.sp(40)
        radius: box.t.sp(7)
        color: box.t.alpha(box.t.fg, offerMa.containsMouse ? 0.11 : 0.07)
        Row {
          anchors.verticalCenter: parent.verticalCenter
          x: box.t.sp(12)
          width: parent.width - box.t.sp(24)
          spacing: box.t.sp(8)
          Icon { anchors.verticalCenter: parent.verticalCenter; name: "link"; size: box.t.sp(16); color: box.t.dim }
          Text {
            anchors.verticalCenter: parent.verticalCenter
            width: parent.width - box.t.sp(24)
            text: box.app.tr("Show link preview", "Mostrar prévia do link") + " · " + box.linkHost
            color: box.t.dim
            font.family: box.t.font
            font.pixelSize: box.t.fsSmall + 1
            textFormat: Text.PlainText
            elide: Text.ElideRight
          }
        }
        MouseArea { id: offerMa; anchors.fill: parent; hoverEnabled: true; cursorShape: Qt.PointingHandCursor; onClicked: box.askLink() }
      }
      LinkCard {
        id: linkBox
        visible: box.linkReady
        app: box.app
        composer: true
        width: parent.width - box.t.sp(48)
        link: box.linkReady ? box.linkInfo : ({})
      }
      Rectangle {
        visible: box.linkLoading
        width: parent.width - box.t.sp(48)
        height: box.t.sp(40)
        radius: box.t.sp(7)
        color: box.t.alpha(box.t.fg, 0.07)
        Text {
          anchors.verticalCenter: parent.verticalCenter
          x: box.t.sp(12)
          text: box.app.tr("Loading link preview…", "Carregando prévia do link…")
          color: box.t.dim
          font.family: box.t.font
          font.pixelSize: box.t.fsSmall + 1
          textFormat: Text.PlainText
        }
      }
      IconButton {
        anchors.right: parent.right
        y: box.t.sp(4)
        icon: "close"
        tip: box.app.tr("Remove preview", "Remover prévia")
        onClicked: { box.linkClosed = box.linkUrl; input.forceActiveFocus() }
      }
    }
    // The message being answered.
    Item {
      visible: !!box.replyTo
      width: parent.width
      height: visible ? quoteBox.height + box.t.sp(4) : 0
      Quote {
        id: quoteBox
        app: box.app
        composer: true
        width: parent.width - box.t.sp(48)
        quote: box.replyTo ? { id: box.replyTo.id, from: box.replyTo.sender, name: box.replyTo.from_me ? "" : box.replyTo.name, kind: box.replyTo.kind,
                               text: box.replyTo.text || L.short(box.replyTo, box.app.lang).text, thumb: box.replyTo.media ? box.replyTo.media.thumb || "" : "" } : null
        onClicked: {}
      }
      IconButton {
        anchors.right: parent.right
        anchors.verticalCenter: parent.verticalCenter
        icon: "close"
        onClicked: box.view.replyTo = null
      }
    }
  }

  Rectangle {
    id: pill
    x: box.t.sp(12)
    y: top.y + top.height + box.t.sp(2)
    width: parent.width - box.t.sp(24)
    height: Math.max(box.t.sp(52), Math.min(scroller.contentHeight, box.t.sp(160)) + box.t.sp(26))
    radius: box.t.sp(26)
    color: box.t.composer

    // ---------------------------------------------------------- typing
    Row {
      id: leftTools
      visible: !box.recording
      x: box.t.sp(6)
      anchors.bottom: parent.bottom
      anchors.bottomMargin: box.t.sp(6)
      spacing: box.t.sp(2)
      IconButton {
        id: attachBtn
        icon: "add"
        tip: box.app.tr("Attach", "Anexar")
        onClicked: box.win.menuAt(attachBtn, [
          { label: box.app.tr("Document", "Documento"), icon: "documentFilled", action: function() { box.attach("document") } },
          { label: box.app.tr("Photos & videos", "Fotos e vídeos"), icon: "image", action: function() { box.attach("media") } },
          { label: box.app.tr("Audio", "Áudio"), icon: "headphones", action: function() { box.attach("audio") } },
          { label: box.app.tr("Paste from clipboard", "Colar da área de transferência"), icon: "copy", hint: "Ctrl+V", action: function() { box.paste() } }
        ], 0, -box.t.sp(210))
      }
      IconButton {
        icon: panel.visible ? "keyboard" : "smiley"
        tip: box.app.tr("Emoji, stickers", "Emojis, figurinhas")
        active: panel.visible
        onClicked: { panel.visible = !panel.visible; input.forceActiveFocus() }
      }
    }

    Flickable {
      id: scroller
      visible: !box.recording
      anchors.left: leftTools.right
      anchors.leftMargin: box.t.sp(8)
      anchors.right: sendBtn.left
      anchors.rightMargin: box.t.sp(6)
      anchors.verticalCenter: parent.verticalCenter
      height: Math.min(contentHeight, box.t.sp(160))
      contentHeight: input.implicitHeight
      contentWidth: width
      clip: true
      boundsBehavior: Flickable.StopAtBounds
      interactive: contentHeight > height
      function ensureVisible(r) {
        if (contentY >= r.y) contentY = r.y
        else if (contentY + height <= r.y + r.height) contentY = r.y + r.height - height
      }
      ScrollBar.vertical: ThinScroll { app: box.app }

      TextEdit {
        id: input
        width: scroller.width
        wrapMode: TextEdit.Wrap
        textFormat: TextEdit.PlainText
        color: box.t.text
        font.family: box.t.font
        font.pixelSize: box.t.fsMsg + 1
        selectByMouse: true
        persistentSelection: true
        selectionColor: box.t.alpha(box.t.accent, 0.4)
        selectedTextColor: box.t.textBright
        onCursorRectangleChanged: scroller.ensureVisible(cursorRectangle)
        onTextChanged: { box.typed(); box.checkMention(); box.checkEmoji(); linkSoon.restart() }
        onCursorPositionChanged: { box.checkMention(); box.checkEmoji() }

        Text {
          textFormat: Text.PlainText
          visible: input.length === 0 && !input.preeditText
          anchors.fill: parent
          verticalAlignment: Text.AlignVCenter
          text: box.app.tr("Type a message", "Digite uma mensagem")
          color: box.t.faint
          font: input.font
          elide: Text.ElideRight
        }

        Keys.onPressed: event => {
          var ctrl = event.modifiers & Qt.ControlModifier, shift = event.modifiers & Qt.ShiftModifier
          if (strip.visible) {
            var plain = !(event.modifiers & (Qt.ShiftModifier | Qt.ControlModifier | Qt.AltModifier))
            if (plain && event.key === Qt.Key_Left) { box.emojiIndex = Math.max(0, box.emojiIndex - 1); event.accepted = true; return }
            if (plain && event.key === Qt.Key_Right) { box.emojiIndex = Math.min(box.emojiMatches.length - 1, box.emojiIndex + 1); event.accepted = true; return }
            if (event.key === Qt.Key_Return || event.key === Qt.Key_Enter || event.key === Qt.Key_Tab) {
              box.pickEmoji(box.emojiMatches[Math.min(box.emojiIndex, box.emojiMatches.length - 1)])
              event.accepted = true
              return
            }
            if (event.key === Qt.Key_Escape) { box.emojiDismissed = box.emojiAt; box.emojiAt = -1; event.accepted = true; return }
          }
          if (mentions.visible) {
            var n = box.mentionMatches.length
            if (event.key === Qt.Key_Up) { box.mentionIndex = (box.mentionIndex - 1 + n) % n; event.accepted = true; return }
            if (event.key === Qt.Key_Down) { box.mentionIndex = (box.mentionIndex + 1) % n; event.accepted = true; return }
            if (event.key === Qt.Key_Tab) { box.pickMention(box.mentionMatches[Math.min(box.mentionIndex, n - 1)]); event.accepted = true; return }
          }
          if ((event.key === Qt.Key_Return || event.key === Qt.Key_Enter)) {
            if (box.mentionAt >= 0 && box.mentionMatches.length) { box.pickMention(box.mentionMatches[Math.min(box.mentionIndex, box.mentionMatches.length - 1)]); event.accepted = true; return }
            if (box.app.enterSends ? !shift : ctrl) { box.send(); event.accepted = true }
            return
          }
          if (event.key === Qt.Key_Escape) {
            if (box.mentionAt >= 0) { box.mentionAt = -1; event.accepted = true; return }
            if (panel.visible) { panel.visible = false; event.accepted = true; return }
            if (box.replyTo) { box.view.replyTo = null; event.accepted = true; return }
            return
          }
          if (event.key === Qt.Key_Up && input.length === 0) { if (box.editLast()) event.accepted = true; return }
          // Shift+Insert too: the box's own paste would take text only.
          if ((ctrl && event.key === Qt.Key_V) || event.matches(StandardKey.Paste)) { box.paste(); event.accepted = true; return }
          if (ctrl && !shift && event.key === Qt.Key_B) { box.wrap("*"); event.accepted = true; return }
          if (ctrl && !shift && event.key === Qt.Key_I) { box.wrap("_"); event.accepted = true; return }
          if (ctrl && shift && event.key === Qt.Key_X) { box.wrap("~"); event.accepted = true; return }
          if (ctrl && shift && event.key === Qt.Key_M) { box.wrap("```"); event.accepted = true; return }
          if (ctrl && shift && event.key === Qt.Key_C) { box.wrap("`"); event.accepted = true; return }
        }
      }
    }

    // ---------------------------------------------------------- recording
    Row {
      visible: box.recording
      anchors.left: parent.left
      anchors.leftMargin: box.t.sp(10)
      anchors.verticalCenter: parent.verticalCenter
      spacing: box.t.sp(14)
      IconButton {
        icon: "delete"
        tip: box.app.tr("Discard", "Descartar")
        color: box.t.danger
        onClicked: box.stopRecording(false)
      }
      Rectangle {
        width: box.t.sp(10); height: width; radius: width / 2
        color: box.t.danger
        anchors.verticalCenter: parent.verticalCenter
        SequentialAnimation on opacity {
          running: box.recording
          loops: Animation.Infinite
          NumberAnimation { to: 0.2; duration: 600 }
          NumberAnimation { to: 1; duration: 600 }
        }
      }
      Text {
        textFormat: Text.PlainText
        text: U.duration((box.recNow - box.recStart) / 1000)
        color: box.t.text
        font.family: box.t.font
        font.pixelSize: box.t.fsName
        anchors.verticalCenter: parent.verticalCenter
      }
      Text {
        textFormat: Text.PlainText
        text: box.app.tr("Recording…", "Gravando…")
        color: box.t.dim
        font.family: box.t.font
        font.pixelSize: box.t.fsText
        anchors.verticalCenter: parent.verticalCenter
      }
    }

    // ---------------------------------------------------------- send / mic
    Item {
      id: sendBtn
      anchors.right: parent.right
      anchors.rightMargin: box.t.sp(6)
      anchors.bottom: parent.bottom
      anchors.bottomMargin: box.t.sp(6)
      width: box.t.sp(40); height: width
      readonly property bool sendMode: box.hasText || box.recording
      Rectangle {
        anchors.fill: parent
        radius: width / 2
        color: sendBtn.sendMode ? box.t.accent : (sma.containsMouse ? box.t.hoverStrong : "transparent")
        Behavior on color { ColorAnimation { duration: 120 } }
      }
      Icon {
        anchors.centerIn: parent
        name: sendBtn.sendMode ? "send" : "micFilled"
        size: box.t.sp(22)
        color: sendBtn.sendMode ? box.t.onBrand : box.t.icon
      }
      MouseArea {
        id: sma
        anchors.fill: parent
        hoverEnabled: true
        cursorShape: Qt.PointingHandCursor
        onClicked: {
          if (box.recording) box.stopRecording(true)
          else if (box.hasText) box.send()
          else box.startRecording()
        }
      }
      Tip { text: box.recording ? box.app.tr("Send", "Enviar") : box.hasText ? box.app.tr("Send", "Enviar") : box.app.tr("Voice message", "Mensagem de voz"); shown: sma.containsMouse; placement: "above" }
    }
  }

  // ------------------------------------------------------------ emoji strip
  // Floats over the conversation, above the box, from where the text starts.
  Item {
    id: strip
    z: 10
    visible: box.emojiAt >= 0 && box.mentionAt < 0 && box.emojiMatches.length > 0 && input.activeFocus && !box.recording
    readonly property real cell: box.t.sp(60)
    readonly property real pad: box.t.sp(10)
    x: pill.x + scroller.x
    y: (panel.visible ? 0 : (top.height > 0 ? top.y : pill.y + box.t.sp(4))) - height
    width: Math.min(box.emojiMatches.length * cell + pad * 2, box.width - x - box.t.sp(16))
    height: box.t.sp(80)

    // A soft shadow, then the card.
    Rectangle {
      anchors.fill: parent
      anchors.topMargin: box.t.sp(3)
      anchors.leftMargin: -box.t.sp(1)
      anchors.rightMargin: -box.t.sp(1)
      anchors.bottomMargin: -box.t.sp(5)
      radius: box.t.sp(14)
      color: Qt.rgba(0, 0, 0, box.t.dark ? 0.35 : 0.14)
    }
    Rectangle {
      anchors.fill: parent
      radius: box.t.sp(12)
      color: box.t.popup
      border.width: 1
      border.color: box.t.line
    }

    ListView {
      id: stripList
      x: strip.pad
      y: box.t.sp(8)
      width: parent.width - strip.pad * 2
      height: box.t.sp(56)
      orientation: ListView.Horizontal
      clip: true
      boundsBehavior: Flickable.StopAtBounds
      model: box.emojiMatches
      delegate: Item {
        id: cellItem
        required property var modelData
        required property int index
        readonly property bool on: index === box.emojiIndex
        width: strip.cell
        height: stripList.height
        Rectangle {
          anchors.centerIn: parent
          width: box.t.sp(52); height: width
          radius: box.t.sp(10)
          color: cellItem.on ? box.t.selected : "transparent"
          border.width: cellItem.on ? box.t.sp(2) : 0
          border.color: box.t.accent
        }
        Text {
          textFormat: Text.PlainText
          anchors.centerIn: parent
          text: cellItem.modelData
          font.family: box.t.emojiFont
          font.pixelSize: box.t.sp(32)
        }
        MouseArea {
          anchors.fill: parent
          hoverEnabled: true
          cursorShape: Qt.PointingHandCursor
          onEntered: box.emojiIndex = cellItem.index
          onClicked: box.pickEmoji(cellItem.modelData)
        }
      }
    }
    // The thin bar under it when there are more than fit.
    Rectangle {
      visible: stripList.visibleArea.widthRatio < 1
      x: stripList.x + stripList.visibleArea.xPosition * stripList.width
      y: stripList.y + stripList.height + box.t.sp(6)
      width: stripList.visibleArea.widthRatio * stripList.width
      height: box.t.sp(4)
      radius: height / 2
      color: box.t.alpha(box.t.fg, 0.3)
    }
  }
}
