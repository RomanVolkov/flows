#import <AppKit/AppKit.h>
#import <Foundation/Foundation.h>
#import <UserNotifications/UserNotifications.h>
#import <dispatch/dispatch.h>

@interface FlowsNotificationDelegate : NSObject <UNUserNotificationCenterDelegate>
@end

@implementation FlowsNotificationDelegate
- (void)userNotificationCenter:(UNUserNotificationCenter *)center
       willPresentNotification:(UNNotification *)notification
         withCompletionHandler:(void (^)(UNNotificationPresentationOptions))completionHandler {
    (void)center;
    (void)notification;
    completionHandler(UNNotificationPresentationOptionBanner | UNNotificationPresentationOptionList | UNNotificationPresentationOptionSound);
}

- (void)userNotificationCenter:(UNUserNotificationCenter *)center
didReceiveNotificationResponse:(UNNotificationResponse *)response
         withCompletionHandler:(void (^)(void))completionHandler {
    (void)center;
    NSString *link = response.notification.request.content.userInfo[@"deep_link"];
    if ([link isKindOfClass:NSString.class] &&
        ([link hasPrefix:@"https://"] || [link hasPrefix:@"http://"])) {
        NSURL *url = [NSURL URLWithString:link];
        if (url) {
            dispatch_async(dispatch_get_main_queue(), ^{
                [[NSWorkspace sharedWorkspace] openURL:url];
            });
        }
    }
    completionHandler();
}
@end

static FlowsNotificationDelegate *flowsNotificationDelegate;

static UNUserNotificationCenter *flowsNotificationCenter(void) {
    UNUserNotificationCenter *center = [UNUserNotificationCenter currentNotificationCenter];
    if (flowsNotificationDelegate == nil) {
        flowsNotificationDelegate = [FlowsNotificationDelegate new];
    }
    center.delegate = flowsNotificationDelegate;
    return center;
}

static void flowsEnqueueNotification(UNUserNotificationCenter *center, UNNotificationRequest *request) {
    [center addNotificationRequest:request withCompletionHandler:^(NSError *error) {
        if (error) {
            NSLog(@"Flows notification delivery failed: %@", error);
        }
    }];
}

void flows_notifications_request_permission(void) {
    dispatch_async(dispatch_get_main_queue(), ^{
        [flowsNotificationCenter() requestAuthorizationWithOptions:(UNAuthorizationOptionAlert | UNAuthorizationOptionSound)
                                                 completionHandler:^(BOOL granted, NSError *error) {
            (void)granted;
            if (error) {
                NSLog(@"Flows notification authorization failed: %@", error);
            }
        }];
    });
}

void flows_notifications_show(const char *title, const char *body, const char *deep_link, int sound) {
    NSString *notificationTitle = title ? [NSString stringWithUTF8String:title] : @"Flows";
    NSString *notificationBody = body ? [NSString stringWithUTF8String:body] : @"";
    NSString *link = deep_link ? [NSString stringWithUTF8String:deep_link] : @"";
    dispatch_async(dispatch_get_main_queue(), ^{
        UNUserNotificationCenter *center = flowsNotificationCenter();
        UNMutableNotificationContent *content = [UNMutableNotificationContent new];
        content.title = notificationTitle;
        content.body = notificationBody;
        content.userInfo = @{ @"deep_link": link };
        if (sound) content.sound = [UNNotificationSound defaultSound];
        NSString *identifier = NSUUID.UUID.UUIDString;
        UNNotificationRequest *request = [UNNotificationRequest requestWithIdentifier:identifier
                                                                               content:content
                                                                               trigger:nil];
        [center getNotificationSettingsWithCompletionHandler:^(UNNotificationSettings *settings) {
            if (settings.authorizationStatus == UNAuthorizationStatusNotDetermined) {
                [center requestAuthorizationWithOptions:(UNAuthorizationOptionAlert | UNAuthorizationOptionSound)
                                      completionHandler:^(BOOL granted, NSError *error) {
                    if (error) {
                        NSLog(@"Flows notification authorization failed: %@", error);
                        return;
                    }
                    if (granted) {
                        flowsEnqueueNotification(center, request);
                    }
                }];
                return;
            }
            flowsEnqueueNotification(center, request);
        }];
    });
}
