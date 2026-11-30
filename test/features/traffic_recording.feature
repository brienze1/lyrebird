Feature: Recording never costs a response, and a slow store never costs a record
  As an engineer or agent reading the traffic log
  I want every served request recorded even when the store is slow
  So that "this request never happened" is only ever said about requests that never happened

  Recording runs behind the response through a bounded queue drained by one
  writer that retries. A slow store delays a record; it never drops it and
  never delays the client. The only thing that drops a record is a full
  queue, and every such drop is counted on GET /__lyrebird/recorder.

  Background:
    Given a fresh temporary Lyrebird data directory

  Scenario: A store slower than five seconds delays the records but loses none
    Given Lyrebird boots
    And a fake upstream server that responds 200 with body "hello" and header "X-Test: 1"
    And an upstream "example.local" configured in partition "default" pointing at the fake upstream
    And another connection holds the store's write lock for "7s"
    When I send 3 GET requests to "/slow-store" on the data plane with host "example.local"
    Then every one of those responses was read in full within "1s"
    And partition "default" holds 3 recorded requests to "/slow-store" within "20s"
    And the recorder reports 0 dropped records

  Scenario: A full queue drops records, counts every drop, and still serves at once
    Given the record queue size is configured to 1
    And Lyrebird boots
    And a fake upstream server that responds 200 with body "hello" and header "X-Test: 1"
    And an upstream "example.local" configured in partition "default" pointing at the fake upstream
    And another connection holds the store's write lock for "7s"
    When I send 5 GET requests to "/full-queue" on the data plane with host "example.local"
    Then every one of those responses was read in full within "1s"
    And the recorder reports at least 1 dropped record
    And recorded plus dropped requests to "/full-queue" in partition "default" add up to 5 within "20s"
