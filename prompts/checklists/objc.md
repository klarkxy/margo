# Objective-C and Objective-C++ review checklist

Focus on memory management, nil/collection crashes, concurrency, and C-bridge safety:

- **ARC and reference cycles**: Check for retain cycles in blocks capturing `self` strongly without weak-strong conversion, delegate properties declared `strong` instead of `weak`, and `assign`/`unsafe_unretained` properties leaving dangling pointers.
- **Core Foundation and error bridging**: Verify `CF*` create/copy objects have matching `CFRelease` on every path, check `__bridge` vs `__bridge_transfer` vs `__bridge_retained` ownership transfers, and ensure `NSError **` out-parameters check `error != NULL` before writing and callers check the boolean/object return value before inspecting `*error`.
- **Nil and collection crashes**: Flag inserting potentially `nil` objects into `NSArray`/`NSDictionary`/`NSSet` literals or mutators (throws `NSInvalidArgumentException`), mutating collections during fast enumeration, and `NSString`/`NSArray` properties declared `strong` instead of `copy` allowing unexpected mutable aliasing.
- **Concurrency and threading**: Check for UIKit/AppKit calls off the main thread, `dispatch_sync` deadlocks onto the current serial or main queue, and unsynchronized access to `nonatomic` mutable properties across queues.
