//go:build desktop && production && darwin

#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wnullability-completeness"
#import <AppKit/AppKit.h>
#import "../macos/TerminalView.m"

extern void flowsNativeTerminalDispatchEvent(
    const char *id,
    const char *eventType,
    const char *ownerID,
    const char *reason,
    const char *title,
    uint64_t scrolled,
    int exitCode,
    bool isOwner
);

@interface FlowsScrollLabel : NSTextField
@end
@implementation FlowsScrollLabel
- (NSView *)hitTest:(NSPoint)point { (void)point; return nil; }
@end

@interface FlowsTerminalView : TerminalView
@property(nonatomic, strong) FlowsScrollLabel *scrollLabel;
@property(nonatomic) NSPoint scrollLabelAnchor;
- (void)updateScrollLabel;
@end
@implementation FlowsTerminalView
- (void)updateScrollLabel {
    uint64_t rows = self.scrolledRows;
    self.scrollLabel.hidden = rows == 0;
    if (!rows) return;
    self.scrollLabel.stringValue = [NSString stringWithFormat:@"↑ %llu lines back · type to return", (unsigned long long)rows];
    [self.scrollLabel sizeToFit];
    NSSize size = self.scrollLabel.frame.size;
    [self.scrollLabel setFrameOrigin:NSMakePoint(self.scrollLabelAnchor.x - size.width,
                                                   self.scrollLabelAnchor.y - size.height / 2)];
}
- (void)removeFromSuperview {
    [self.scrollLabel removeFromSuperview];
    [super removeFromSuperview];
}
@end

static NSMutableDictionary<NSString *, TerminalView *> *flowsNativeViews(void) {
    static NSMutableDictionary<NSString *, TerminalView *> *views = nil;
    static dispatch_once_t onceToken;
    dispatch_once(&onceToken, ^{
        views = [NSMutableDictionary dictionary];
    });
    return views;
}

static void runOnMainSync(dispatch_block_t block) {
    if (NSThread.isMainThread) {
        block();
    } else {
        dispatch_sync(dispatch_get_main_queue(), block);
    }
}

static NSWindow *flowsTargetWindow(void) {
    if (NSApp.keyWindow.contentView) return NSApp.keyWindow;
    if (NSApp.mainWindow.contentView) return NSApp.mainWindow;
    for (NSWindow *w in NSApp.windows) {
        if (w.isVisible && w.contentView && ![w isKindOfClass:NSPanel.class]) {
            return w;
        }
    }
    return NSApp.windows.firstObject;
}

static NSRect flowsContentFrame(NSView *contentView, double x, double y, double width, double height) {
    CGFloat w = MAX(1.0, width);
    CGFloat h = MAX(1.0, height);
    CGFloat frameY = contentView.isFlipped ? y : (contentView.bounds.size.height - y - h);
    return NSMakeRect(x, frameY, w, h);
}

bool flowsNativeTerminalOpen(const char *cid, const char *cexe, const char *csocketPath, const char *csessionID, const char *cnonce, const char *cconfigText, double x, double y, double width, double height, float fontSize) {
    NSString *viewID = [NSString stringWithUTF8String:cid];
    NSString *exe = [NSString stringWithUTF8String:cexe];
    NSString *socketPath = [NSString stringWithUTF8String:csocketPath];
    NSString *sessionID = [NSString stringWithUTF8String:csessionID];
    NSString *nonce = (cnonce && cnonce[0] != '\0') ? [NSString stringWithUTF8String:cnonce] : nil;
    NSString *configText = (cconfigText && cconfigText[0] != '\0') ? [NSString stringWithUTF8String:cconfigText] : nil;

    __block BOOL opened = NO;
    runOnMainSync(^{
        NSWindow *window = flowsTargetWindow();
        NSView *contentView = window.contentView;
        if (!window || !contentView) return;

        if (![FlowsGhosttyRuntime.sharedRuntime applyGhosttyConfig:configText]) return;

        TerminalView *existing = flowsNativeViews()[viewID];
        if (existing) {
            [existing detach];
            [existing removeFromSuperview];
            [flowsNativeViews() removeObjectForKey:viewID];
        }

        NSRect frame = flowsContentFrame(contentView, x, y, width, height);
        FlowsTerminalView *view = [[FlowsTerminalView alloc] initWithFrame:frame];

        __weak TerminalView *weakView = view;
        view.onReady = ^{
            TerminalView *v = weakView;
            flowsNativeTerminalDispatchEvent(viewID.UTF8String, "ready", NULL, NULL, NULL, v ? v.initialScrolledRows : 0, 0, v ? v.inputOwner : false);
        };
        view.onInputOwnerChanged = ^(BOOL isOwner) {
            TerminalView *v = weakView;
            flowsNativeTerminalDispatchEvent(viewID.UTF8String, "input_owner", v.ownerID.UTF8String, NULL, NULL, v ? v.scrolledRows : 0, 0, isOwner);
        };
        __weak FlowsTerminalView *scrollView = view;
        view.onScrollbar = ^(uint64_t total, uint64_t offset, uint64_t len) {
            (void)total; (void)offset; (void)len;
            [scrollView updateScrollLabel];
        };
        view.onTitle = ^(NSString *title) {
            flowsNativeTerminalDispatchEvent(viewID.UTF8String, "title", NULL, NULL, title.UTF8String, 0, 0, false);
        };
        view.onFenced = ^(NSString *reason) {
            flowsNativeTerminalDispatchEvent(viewID.UTF8String, "fenced", NULL, reason.UTF8String, NULL, 0, 0, false);
        };
        view.onExit = ^(int code) {
            flowsNativeTerminalDispatchEvent(viewID.UTF8String, "exit", NULL, NULL, NULL, 0, code, false);
        };
        view.onCloseShortcut = ^{
            flowsNativeTerminalDispatchEvent(viewID.UTF8String, "close_requested", NULL, NULL, NULL, 0, 0, false);
        };
        view.onDisplayChanged = ^{
            flowsNativeTerminalDispatchEvent(viewID.UTF8String, "display_changed", NULL, NULL, NULL, 0, 0, false);
        };

        [contentView addSubview:view positioned:NSWindowAbove relativeTo:nil];
        if (![view attachWithExecutable:exe
                             subcommand:@"--native-attach"
                             socketPath:socketPath
                              sessionID:sessionID
                               clientID:viewID
                                  nonce:nonce
                                  epoch:0
                               fontSize:fontSize]) {
            [view removeFromSuperview];
            return;
        }
        if (view.layer) {
            view.layer.cornerRadius = 7.0;
            view.layer.maskedCorners = kCALayerMinXMinYCorner | kCALayerMaxXMinYCorner;
            view.layer.masksToBounds = YES;
        }
        flowsNativeViews()[viewID] = view;
        [window makeFirstResponder:view];
        opened = YES;
    });
    return opened;
}

void flowsNativeTerminalApplyConfig(const char *cconfigText) {
    NSString *configText = (cconfigText && cconfigText[0] != '\0') ? [NSString stringWithUTF8String:cconfigText] : nil;
    if (configText.length == 0) return;
    runOnMainSync(^{
        if (FlowsGhosttyRuntime.sharedRuntime.app) {
            [FlowsGhosttyRuntime.sharedRuntime applyGhosttyConfig:configText];
        }
    });
}

bool flowsNativeTerminalSetBounds(const char *cid, double x, double y, double width, double height) {
    NSString *viewID = [NSString stringWithUTF8String:cid];
    __block BOOL updated = NO;
    runOnMainSync(^{
        TerminalView *view = flowsNativeViews()[viewID];
        NSView *contentView = view.superview;
        if (!view || !contentView) return;
        view.frame = flowsContentFrame(contentView, x, y, width, height);
        [view syncSize];
        updated = YES;
    });
    return updated;
}

void flowsNativeTerminalLayoutScrollLabel(const char *cid, double right, double center, double red, double green, double blue) {
    NSString *viewID = [NSString stringWithUTF8String:cid];
    runOnMainSync(^{
        FlowsTerminalView *view = (FlowsTerminalView *)flowsNativeViews()[viewID];
        NSView *content = view.superview;
        if (!content) return;
        if (!view.scrollLabel) {
            view.scrollLabel = [FlowsScrollLabel labelWithString:@""];
            view.scrollLabel.font = [NSFont fontWithName:@"IosevkaTerm Nerd Font Mono" size:11] ?:
                [NSFont monospacedSystemFontOfSize:11 weight:NSFontWeightRegular];
            [content addSubview:view.scrollLabel positioned:NSWindowAbove relativeTo:view];
        }
        view.scrollLabel.textColor = [NSColor colorWithSRGBRed:red green:green blue:blue alpha:1];
        view.scrollLabelAnchor = NSMakePoint(right, content.isFlipped ? center : NSHeight(content.bounds) - center);
        [view updateScrollLabel];
    });
}

bool flowsNativeTerminalFocus(const char *cid) {
    NSString *viewID = [NSString stringWithUTF8String:cid];
    __block BOOL focused = NO;
    runOnMainSync(^{
        TerminalView *view = flowsNativeViews()[viewID];
        if (!view || !view.window) return;
        [view.window makeFirstResponder:view];
        focused = YES;
    });
    return focused;
}

bool flowsNativeTerminalClaimInput(const char *cid) {
    NSString *viewID = [NSString stringWithUTF8String:cid];
    __block BOOL claimed = NO;
    runOnMainSync(^{
        TerminalView *view = flowsNativeViews()[viewID];
        if (!view) return;
        [view claimInput];
        claimed = YES;
    });
    return claimed;
}

void flowsNativeTerminalClose(const char *cid) {
    NSString *viewID = [NSString stringWithUTF8String:cid];
    runOnMainSync(^{
        TerminalView *view = flowsNativeViews()[viewID];
        if (!view) return;
        NSWindow *window = view.window;
        [view detach];
        [view removeFromSuperview];
        [flowsNativeViews() removeObjectForKey:viewID];
        if (window && window.contentView) {
            [window makeFirstResponder:window.contentView];
        }
    });
}

#pragma clang diagnostic pop
